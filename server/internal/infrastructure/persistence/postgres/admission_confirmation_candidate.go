package postgres

import (
	"context"
	"database/sql"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
	"time"
)

type admissionConfirmationObservation interface {
	Valid(context.Context) error
	ConfirmAdmission(context.Context, restoreevidence.AdmissionV3, restoreevidence.WithdrawalV2) error
}
type admissionConfirmationCandidate struct{ ConfirmedAt, EligibleAt time.Time }

func admissionNextCutoff(t time.Time) time.Time {
	jst := time.FixedZone("JST", 9*60*60)
	d := t.In(jst)
	return time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, jst).UTC()
}

// recordAdmissionConfirmationCandidate writes only an untrusted, unconnected
// DB candidate. The observer may be forged or lose its lease before commit;
// this method never creates a withdrawal request or authorizes a batch.
func (r *Repository) recordAdmissionConfirmationCandidate(ctx context.Context, owner, request string, observer admissionConfirmationObservation) (admissionConfirmationCandidate, error) {
	user := identity.UserID(ctx)
	if r == nil || user <= 0 || observer == nil {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	j := admissionV3Journal{repo: r}
	before, err := j.LoadAdmission(ctx, owner, request)
	if err != nil || before.Attempt == nil {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	if observer.Valid(ctx) != nil || observer.ConfirmAdmission(ctx, *before.Attempt, before.Parent) != nil || observer.Valid(ctx) != nil {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout='5s'`); err != nil {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(1634890337,1)`); err != nil {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	var actual string
	var active bool
	if tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1 FOR NO KEY UPDATE`, user).Scan(&actual, &active) != nil || !active || actual != owner {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	after, err := loadAdmissionV3(ctx, tx, user, owner, request)
	if err != nil || after.Attempt == nil || after.Expected != before.Expected || after.Parent != before.Parent || *after.Attempt != *before.Attempt {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	var child bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM evidence_intents WHERE user_id=$1 AND request_operation_id=$2)`, user, request).Scan(&child) != nil || child {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	var out admissionConfirmationCandidate
	var op, digest string
	var gen int64
	var existing bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=$1)`, user).Scan(&existing) != nil || existing {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	err = tx.QueryRowContext(ctx, `SELECT confirmation_operation_id,generation,digest,confirmed_at,eligible_at FROM withdrawal_admission_confirmations WHERE user_id=$1 AND request_operation_id=$2`, user, request).Scan(&op, &gen, &digest, &out.ConfirmedAt, &out.EligibleAt)
	if err == sql.ErrNoRows {
		busy, e := withdrawalUnresolvedWork(ctx, tx, user)
		if e != nil || busy {
			return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
		}
		if tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&out.ConfirmedAt) != nil {
			return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
		}
		logical, e := time.Parse(time.RFC3339Nano, after.Expected.LogicalAt)
		if e != nil || out.ConfirmedAt.Before(logical) {
			return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
		}
		out.EligibleAt = admissionNextCutoff(out.ConfirmedAt)
		result, e := tx.ExecContext(ctx, `INSERT INTO withdrawal_admission_confirmations(user_id,request_operation_id,confirmation_operation_id,generation,digest,confirmed_at,eligible_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, user, request, after.Expected.OperationID, int64(after.Attempt.Generation), after.Attempt.Digest, out.ConfirmedAt, out.EligibleAt)
		if e != nil {
			return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
		}
		n, e := result.RowsAffected()
		if e != nil || n != 1 {
			return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
		}
		expectedTime, expectedEligible := out.ConfirmedAt, out.EligibleAt
		err = tx.QueryRowContext(ctx, `SELECT confirmation_operation_id,generation,digest,confirmed_at,eligible_at FROM withdrawal_admission_confirmations WHERE user_id=$1 AND request_operation_id=$2`, user, request).Scan(&op, &gen, &digest, &out.ConfirmedAt, &out.EligibleAt)
		if err != nil || !out.ConfirmedAt.Equal(expectedTime) || !out.EligibleAt.Equal(expectedEligible) {
			return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
		}
	} else if err != nil {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	expectedEligible := admissionNextCutoff(out.ConfirmedAt)
	logical, e := time.Parse(time.RFC3339Nano, after.Expected.LogicalAt)
	if e != nil || out.ConfirmedAt.Before(logical) || !out.EligibleAt.Equal(expectedEligible) || op != after.Expected.OperationID || gen <= 0 || uint64(gen) != after.Attempt.Generation || digest != after.Attempt.Digest || out.ConfirmedAt.IsZero() {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	if tx.Commit() != nil {
		return admissionConfirmationCandidate{}, errEvidenceIntentUnknown
	}
	return out, nil
}
