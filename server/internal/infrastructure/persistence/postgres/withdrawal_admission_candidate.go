package postgres

import (
	"context"
	"database/sql"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// admissionObservation is a test/candidate authority, not proof of AWS
// identity or an exclusive writer. It must not be wired to runtime admission.
type admissionObservation interface {
	Valid(context.Context) error
	ConfirmWithdrawal(context.Context, restoreevidence.WithdrawalV2) error
}

// reserveWithdrawalAdmissionCandidate records only an external-pending
// reservation. It never creates withdrawal_requests, releases a lease or
// accepts a withdrawal. Confirmation is not atomic with the DB commit and is
// therefore insufficient for runtime admission or recovery.
func (r *Repository) reserveWithdrawalAdmissionCandidate(ctx context.Context, p withdrawalV2Payload, attempt restoreevidence.WithdrawalV2, confirmationID string, observation admissionObservation) (time.Time, error) {
	user := identity.UserID(ctx)
	if r == nil || user <= 0 || p.Kind != "withdrawal_requested" || !validV2Attempt(p, attempt) || !evidenceIDPattern.MatchString(confirmationID) || confirmationID == p.OperationID || observation == nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	// Authorize the fixed attempt before disclosing it to the external
	// observer. The write transaction below repeats these checks under locks.
	readTx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	var readOwner, source string
	var active bool
	err = readTx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1`, user).Scan(&readOwner, &active)
	got, fixed, readErr := readWithdrawalV2Attempt(ctx, readTx, user, p.OwnerID, p.OperationID, false)
	sourceErr := readTx.QueryRowContext(ctx, `SELECT preparation_source FROM evidence_intents WHERE user_id=$1 AND operation_id=$2`, user, p.OperationID).Scan(&source)
	if err != nil || readErr != nil || sourceErr != nil || !active || readOwner != p.OwnerID || got != p || fixed == nil || *fixed != attempt || source != "db_boundary" {
		readTx.Rollback()
		return time.Time{}, errEvidenceIntentUnknown
	}
	if readTx.Commit() != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	if observation.Valid(ctx) != nil || observation.ConfirmWithdrawal(ctx, attempt) != nil || observation.Valid(ctx) != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout='5s'`); err != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(1634890337,1)`); err != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	var owner string
	active = false
	if err = tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1 FOR NO KEY UPDATE`, user).Scan(&owner, &active); err != nil || !active || owner != p.OwnerID {
		return time.Time{}, errEvidenceIntentUnknown
	}
	got, fixed, err = readWithdrawalV2Attempt(ctx, tx, user, owner, p.OperationID, true)
	if err != nil || got != p || fixed == nil || *fixed != attempt {
		return time.Time{}, errEvidenceIntentUnknown
	}
	source = ""
	var child bool
	if err = tx.QueryRowContext(ctx, `SELECT preparation_source, EXISTS(SELECT 1 FROM evidence_intents child WHERE child.user_id=$1 AND child.request_operation_id=$2) FROM evidence_intents WHERE user_id=$1 AND operation_id=$2`, user, p.OperationID).Scan(&source, &child); err != nil || source != "db_boundary" || child {
		return time.Time{}, errEvidenceIntentUnknown
	}
	var oldOwner, oldLedger, oldConfirmation, oldDigest string
	var oldGeneration int64
	var logical time.Time
	preparedAt, err := time.Parse(time.RFC3339Nano, p.RequestedAt)
	if err != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	err = tx.QueryRowContext(ctx, `SELECT owner_id,ledger_id,confirmation_operation_id,attempt_generation,attempt_digest,logical_at FROM withdrawal_admission_candidates WHERE user_id=$1 AND request_operation_id=$2`, user, p.OperationID).Scan(&oldOwner, &oldLedger, &oldConfirmation, &oldGeneration, &oldDigest, &logical)
	if err == sql.ErrNoRows {
		var accepted bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=$1)`, user).Scan(&accepted); err != nil || accepted {
			return time.Time{}, errEvidenceIntentUnknown
		}
		if withdrawalBatchReady(ctx, tx) != nil {
			return time.Time{}, errEvidenceIntentUnknown
		}
		busy, err := withdrawalUnresolvedWork(ctx, tx, user)
		if err != nil || busy {
			return time.Time{}, errEvidenceIntentUnknown
		}
		if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&logical); err != nil {
			return time.Time{}, errEvidenceIntentUnknown
		}
		if logical.Before(preparedAt) {
			return time.Time{}, errEvidenceIntentUnknown
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO withdrawal_admission_candidates(user_id,request_operation_id,confirmation_operation_id,owner_id,ledger_id,attempt_generation,attempt_digest,logical_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, user, p.OperationID, confirmationID, p.OwnerID, p.LedgerID, int64(attempt.Generation), attempt.Digest, logical)
		if err != nil {
			return time.Time{}, errEvidenceIntentUnknown
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return time.Time{}, errEvidenceIntentUnknown
		}
		insertedTime := logical
		if err = tx.QueryRowContext(ctx, `SELECT owner_id,ledger_id,confirmation_operation_id,attempt_generation,attempt_digest,logical_at FROM withdrawal_admission_candidates WHERE user_id=$1 AND request_operation_id=$2`, user, p.OperationID).Scan(&oldOwner, &oldLedger, &oldConfirmation, &oldGeneration, &oldDigest, &logical); err != nil || !logical.Equal(insertedTime) {
			return time.Time{}, errEvidenceIntentUnknown
		}
	} else if err != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	if oldOwner != p.OwnerID || oldLedger != p.LedgerID || oldConfirmation != confirmationID || oldGeneration != int64(attempt.Generation) || oldDigest != attempt.Digest || logical.IsZero() || logical.Before(preparedAt) {
		return time.Time{}, errEvidenceIntentUnknown
	}
	if tx.Commit() != nil {
		return time.Time{}, errEvidenceIntentUnknown
	}
	return logical.UTC(), nil
}
