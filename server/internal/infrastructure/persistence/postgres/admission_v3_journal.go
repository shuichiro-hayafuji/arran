package postgres

import (
	"context"
	"database/sql"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type admissionV3Journal struct{ repo *Repository }

// AdmissionJournal is an unconnected candidate. It cannot accept withdrawals.
func (r *Repository) AdmissionJournal() evidenceflow.AdmissionJournal {
	return admissionV3Journal{repo: r}
}

func loadAdmissionV3(ctx context.Context, tx *sql.Tx, user int64, owner, request string) (evidenceflow.AdmissionIntent, error) {
	p, parent, err := readWithdrawalV2Attempt(ctx, tx, user, owner, request, false)
	if err != nil || parent == nil || p.Kind != "withdrawal_requested" {
		return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
	}
	var confirmation, storedOwner, ledger, digest string
	var gen int64
	var logical time.Time
	err = tx.QueryRowContext(ctx, `SELECT confirmation_operation_id,owner_id,ledger_id,attempt_generation,attempt_digest,logical_at FROM withdrawal_admission_candidates WHERE user_id=$1 AND request_operation_id=$2`, user, request).Scan(&confirmation, &storedOwner, &ledger, &gen, &digest, &logical)
	if err != nil || storedOwner != owner || ledger != p.LedgerID || gen <= 0 || uint64(gen) != parent.Generation || digest != parent.Digest || logical.IsZero() || !evidenceIDPattern.MatchString(confirmation) {
		return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
	}
	preparedAt, err := time.Parse(time.RFC3339Nano, parent.RequestedAt)
	if err != nil || logical.Before(preparedAt) {
		return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
	}
	expected := restoreevidence.AdmissionV3{Version: 3, LedgerID: ledger, OwnerID: owner, OperationID: confirmation, PreparationOperationID: request, PreparationGeneration: parent.Generation, PreparationDigest: parent.Digest, LogicalAt: logical.UTC().Format(time.RFC3339Nano)}
	var attemptGen int64
	var attemptPrevious, attemptDigest, attemptOp string
	err = tx.QueryRowContext(ctx, `SELECT confirmation_operation_id,generation,previous,digest FROM withdrawal_admission_attempts WHERE user_id=$1 AND request_operation_id=$2`, user, request).Scan(&attemptOp, &attemptGen, &attemptPrevious, &attemptDigest)
	var attempt *restoreevidence.AdmissionV3
	if err == nil {
		e := expected
		if attemptOp != confirmation || attemptGen <= 0 {
			return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
		}
		e.Generation = uint64(attemptGen)
		e.Previous = attemptPrevious
		e.Digest = attemptDigest
		if e.Generation <= parent.Generation || !lowerHexDigest.MatchString(e.Previous) || !lowerHexDigest.MatchString(e.Digest) || e.Digest != restoreevidence.AdmissionV3Digest(e) || (e.Generation == parent.Generation+1 && e.Previous != parent.Digest) {
			return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
		}
		attempt = &e
	} else if err != sql.ErrNoRows {
		return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
	}
	return evidenceflow.AdmissionIntent{Expected: expected, Attempt: attempt, Parent: *parent}, nil
}
func (j admissionV3Journal) LoadAdmission(ctx context.Context, owner, request string) (evidenceflow.AdmissionIntent, error) {
	user := identity.UserID(ctx)
	if j.repo == nil || user <= 0 || !evidenceIDPattern.MatchString(owner) || !evidenceIDPattern.MatchString(request) {
		return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
	}
	tx, err := j.repo.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	var actual string
	var active bool
	if tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1`, user).Scan(&actual, &active) != nil || actual != owner || !active {
		return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
	}
	in, err := loadAdmissionV3(ctx, tx, user, owner, request)
	if err != nil || tx.Commit() != nil {
		return evidenceflow.AdmissionIntent{}, errEvidenceIntentUnknown
	}
	return in, nil
}
func (j admissionV3Journal) BindAdmission(ctx context.Context, in evidenceflow.AdmissionIntent, e restoreevidence.AdmissionV3) error {
	user := identity.UserID(ctx)
	if j.repo == nil || user <= 0 || e.Generation == 0 || e.Generation > uint64(^uint64(0)>>1) || e.Digest != restoreevidence.AdmissionV3Digest(e) {
		return errEvidenceIntentUnknown
	}
	tx, err := j.repo.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	var owner string
	var active bool
	if tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1 FOR NO KEY UPDATE`, user).Scan(&owner, &active) != nil || owner != e.OwnerID || !active {
		return errEvidenceIntentUnknown
	}
	current, err := loadAdmissionV3(ctx, tx, user, owner, e.PreparationOperationID)
	if err != nil || current.Expected != in.Expected || current.Parent != in.Parent {
		return errEvidenceIntentUnknown
	}
	expected := current.Expected
	expected.Generation = e.Generation
	expected.Previous = e.Previous
	expected.Digest = e.Digest
	if expected != e || !lowerHexDigest.MatchString(e.Previous) || !lowerHexDigest.MatchString(e.Digest) || e.Generation <= current.Parent.Generation || (e.Generation == current.Parent.Generation+1 && e.Previous != current.Parent.Digest) {
		return errEvidenceIntentUnknown
	}
	if current.Attempt != nil {
		if *current.Attempt != e {
			return errEvidenceIntentUnknown
		}
	} else {
		result, err := tx.ExecContext(ctx, `INSERT INTO withdrawal_admission_attempts(user_id,request_operation_id,confirmation_operation_id,generation,previous,digest) VALUES($1,$2,$3,$4,$5,$6)`, user, e.PreparationOperationID, e.OperationID, int64(e.Generation), e.Previous, e.Digest)
		if err != nil {
			return errEvidenceIntentUnknown
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return errEvidenceIntentUnknown
		}
		reread, err := loadAdmissionV3(ctx, tx, user, owner, e.PreparationOperationID)
		if err != nil || reread.Attempt == nil || *reread.Attempt != e {
			return errEvidenceIntentUnknown
		}
	}
	if tx.Commit() != nil {
		return errEvidenceIntentUnknown
	}
	return nil
}
