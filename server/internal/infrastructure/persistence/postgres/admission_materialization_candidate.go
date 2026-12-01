package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

type materializationCandidate struct{ RequestTime, MaterializedAt, EligibleAt time.Time }

// materializeWithdrawalCandidate is unconnected and must only be used in an
// isolated candidate environment. An observer may be forged or lose its lease
// before DB commit: success is not authorization for production or recovery.
func (r *Repository) materializeWithdrawalCandidate(ctx context.Context, owner, request string, observer admissionConfirmationObservation) (materializationCandidate, error) {
	user := identity.UserID(ctx)
	if r == nil || user <= 0 || observer == nil {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	before, err := (admissionV3Journal{repo: r}).LoadAdmission(ctx, owner, request)
	if err != nil || before.Attempt == nil {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	if observer.Valid(ctx) != nil || observer.ConfirmAdmission(ctx, *before.Attempt, before.Parent) != nil || observer.Valid(ctx) != nil {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout='5s'`); err != nil {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(1634890337,1)`); err != nil {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	var actual string
	var active bool
	if tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1 FOR NO KEY UPDATE`, user).Scan(&actual, &active) != nil || !active || actual != owner {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	after, err := loadAdmissionV3(ctx, tx, user, owner, request)
	if err != nil || after.Attempt == nil || after.Expected != before.Expected || after.Parent != before.Parent || *after.Attempt != *before.Attempt {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	var child bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM evidence_intents WHERE user_id=$1 AND request_operation_id=$2)`, user, request).Scan(&child) != nil || child {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	var confirmOp, confirmDigest string
	var confirmGen int64
	var confirmAt, confirmEligible time.Time
	if tx.QueryRowContext(ctx, `SELECT confirmation_operation_id,generation,digest,confirmed_at,eligible_at FROM withdrawal_admission_confirmations WHERE user_id=$1 AND request_operation_id=$2`, user, request).Scan(&confirmOp, &confirmGen, &confirmDigest, &confirmAt, &confirmEligible) != nil || confirmOp != after.Expected.OperationID || confirmGen <= 0 || uint64(confirmGen) != after.Attempt.Generation || confirmDigest != after.Attempt.Digest || confirmAt.IsZero() || !confirmEligible.Equal(admissionNextCutoff(confirmAt)) {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	logical, err := time.Parse(time.RFC3339Nano, after.Expected.LogicalAt)
	if err != nil || confirmAt.Before(logical) {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	var out materializationCandidate
	var storedOwner, ledger, storedOp, digest string
	var generation int64
	err = tx.QueryRowContext(ctx, `SELECT owner_id,ledger_id,confirmation_operation_id,generation,digest,logical_at,materialized_at,eligible_at FROM withdrawal_materialization_candidates WHERE user_id=$1 AND request_operation_id=$2`, user, request).Scan(&storedOwner, &ledger, &storedOp, &generation, &digest, &out.RequestTime, &out.MaterializedAt, &out.EligibleAt)
	if err == sql.ErrNoRows {
		var exists bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=$1)`, user).Scan(&exists) != nil || exists {
			return materializationCandidate{}, errEvidenceIntentUnknown
		}
		busy, e := withdrawalUnresolvedWork(ctx, tx, user)
		if e != nil || busy {
			return materializationCandidate{}, errEvidenceIntentUnknown
		}
		if tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&out.MaterializedAt) != nil || out.MaterializedAt.Before(confirmAt) {
			return materializationCandidate{}, errEvidenceIntentUnknown
		}
		out.RequestTime = logical
		out.EligibleAt = admissionNextCutoff(out.MaterializedAt)
		result, e := tx.ExecContext(ctx, `INSERT INTO withdrawal_requests(user_id,requested_at) VALUES($1,$2)`, user, logical)
		if e != nil {
			return materializationCandidate{}, errEvidenceIntentUnknown
		}
		n, e := result.RowsAffected()
		if e != nil || n != 1 {
			return materializationCandidate{}, errEvidenceIntentUnknown
		}
		result, e = tx.ExecContext(ctx, `INSERT INTO withdrawal_materialization_candidates(user_id,request_operation_id,confirmation_operation_id,owner_id,ledger_id,generation,digest,logical_at,materialized_at,eligible_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, user, request, after.Expected.OperationID, owner, after.Expected.LedgerID, int64(after.Attempt.Generation), after.Attempt.Digest, logical, out.MaterializedAt, out.EligibleAt)
		if e != nil {
			return materializationCandidate{}, errEvidenceIntentUnknown
		}
		n, e = result.RowsAffected()
		if e != nil || n != 1 {
			return materializationCandidate{}, errEvidenceIntentUnknown
		}
		want := out
		if tx.QueryRowContext(ctx, `SELECT owner_id,ledger_id,confirmation_operation_id,generation,digest,logical_at,materialized_at,eligible_at FROM withdrawal_materialization_candidates WHERE user_id=$1 AND request_operation_id=$2`, user, request).Scan(&storedOwner, &ledger, &storedOp, &generation, &digest, &out.RequestTime, &out.MaterializedAt, &out.EligibleAt) != nil || !out.RequestTime.Equal(want.RequestTime) || !out.MaterializedAt.Equal(want.MaterializedAt) || !out.EligibleAt.Equal(want.EligibleAt) {
			return materializationCandidate{}, errEvidenceIntentUnknown
		}
	} else if err != nil {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	var requestAt time.Time
	var completed sql.NullTime
	if tx.QueryRowContext(ctx, `SELECT requested_at,completed_at FROM withdrawal_requests WHERE user_id=$1`, user).Scan(&requestAt, &completed) != nil || completed.Valid || !requestAt.Equal(logical) || storedOwner != owner || ledger != after.Expected.LedgerID || storedOp != after.Expected.OperationID || generation <= 0 || uint64(generation) != after.Attempt.Generation || digest != after.Attempt.Digest || !out.RequestTime.Equal(logical) || out.MaterializedAt.Before(confirmAt) || !out.EligibleAt.Equal(admissionNextCutoff(out.MaterializedAt)) {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	if tx.Commit() != nil {
		return materializationCandidate{}, errEvidenceIntentUnknown
	}
	return out, nil
}

// runWithdrawalV3BatchCandidate is isolated and unconnected. A real batch
// requires trusted external provenance, durable completion evidence and fencing.
func (r *Repository) runWithdrawalV3BatchCandidate(ctx context.Context, now time.Time) error {
	gate, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer gate.Rollback()
	if _, err = gate.ExecContext(ctx, `SET LOCAL lock_timeout='5s'`); err != nil {
		return err
	}
	if _, err = gate.ExecContext(ctx, `SELECT pg_advisory_xact_lock(1634890337,1)`); err != nil {
		return err
	}
	var current time.Time
	if err = gate.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&current); err != nil {
		return err
	}
	if now.After(current) {
		return errEvidenceIntentUnknown
	}
	jst := time.FixedZone("JST", 9*60*60)
	d := now.In(jst)
	cutoff := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, jst)
	rows, err := gate.QueryContext(ctx, `SELECT m.user_id FROM withdrawal_materialization_candidates m WHERE m.eligible_at <= $1 ORDER BY m.user_id`, cutoff)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	var failed []error
	for _, id := range ids {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = r.completeWithdrawalV3Candidate(ctx, id, cutoff); err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) > 0 {
		return errors.Join(failed...)
	}
	return gate.Commit()
}
func (r *Repository) completeWithdrawalV3Candidate(ctx context.Context, user int64, cutoff time.Time) error {
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout='5s'`); err != nil {
		return err
	}
	var owner string
	var active bool
	if err = tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1 FOR NO KEY UPDATE SKIP LOCKED`, user).Scan(&owner, &active); err != nil {
		return err
	}
	var requestAt time.Time
	var completed sql.NullTime
	if err = tx.QueryRowContext(ctx, `SELECT requested_at,completed_at FROM withdrawal_requests WHERE user_id=$1 FOR UPDATE SKIP LOCKED`, user).Scan(&requestAt, &completed); err != nil {
		return err
	}
	var req, op, storedOwner, ledger, digest string
	var gen int64
	var logical, materialized, eligible time.Time
	if err = tx.QueryRowContext(ctx, `SELECT request_operation_id,confirmation_operation_id,owner_id,ledger_id,generation,digest,logical_at,materialized_at,eligible_at FROM withdrawal_materialization_candidates WHERE user_id=$1`, user).Scan(&req, &op, &storedOwner, &ledger, &gen, &digest, &logical, &materialized, &eligible); err != nil {
		return err
	}
	var current time.Time
	if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&current); err != nil {
		return err
	}
	if cutoff.After(current) || current.Before(eligible) {
		return errEvidenceIntentUnknown
	}
	in, err := loadAdmissionV3(ctx, tx, user, owner, req)
	if err != nil || in.Attempt == nil || storedOwner != owner || ledger != in.Expected.LedgerID || op != in.Expected.OperationID || gen <= 0 || uint64(gen) != in.Attempt.Generation || digest != in.Attempt.Digest {
		return errEvidenceIntentUnknown
	}
	expected, err := time.Parse(time.RFC3339Nano, in.Expected.LogicalAt)
	if err != nil || !expected.Equal(logical) || !requestAt.Equal(logical) || !requestAt.Before(cutoff) || !eligible.Equal(admissionNextCutoff(materialized)) || eligible.After(cutoff) {
		return errEvidenceIntentUnknown
	}
	var cOp, cDigest string
	var cGen int64
	var confirmed, cEligible time.Time
	if err = tx.QueryRowContext(ctx, `SELECT confirmation_operation_id,generation,digest,confirmed_at,eligible_at FROM withdrawal_admission_confirmations WHERE user_id=$1 AND request_operation_id=$2`, user, req).Scan(&cOp, &cGen, &cDigest, &confirmed, &cEligible); err != nil || cOp != op || cGen != gen || cDigest != digest || confirmed.Before(logical) || confirmed.After(materialized) || !cEligible.Equal(admissionNextCutoff(confirmed)) {
		return errEvidenceIntentUnknown
	}
	if completed.Valid {
		// Old or incomplete records cannot prove this operation was completed.
		var valid bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM withdrawal_completion_candidates c JOIN withdrawal_materialization_candidates m ON m.user_id=c.user_id JOIN evidence_operation_namespace n ON n.operation_id=c.completion_operation_id AND n.owner_user_id=c.user_id AND n.source='withdrawal_completion' AND n.request_operation_id=c.request_operation_id WHERE c.user_id=$1 AND c.owner_id=$2 AND c.request_operation_id=m.request_operation_id AND c.confirmation_operation_id=m.confirmation_operation_id AND c.ledger_id=m.ledger_id AND c.admission_generation=m.generation AND c.admission_digest=m.digest AND c.processed_at=$3 AND c.processed_at>=m.eligible_at AND NOT EXISTS (SELECT 1 FROM auth_sessions WHERE user_id=$1))`, user, owner, completed.Time).Scan(&valid)
		if err != nil || active || !valid {
			return errEvidenceIntentUnknown
		}
		return tx.Commit()
	}
	if !active {
		return errEvidenceIntentUnknown
	}
	var child bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM evidence_intents WHERE user_id=$1 AND request_operation_id=$2)`, user, req).Scan(&child) != nil || child {
		return errEvidenceIntentUnknown
	}
	busy, err := withdrawalUnresolvedWork(ctx, tx, user)
	if err != nil || busy {
		return errEvidenceIntentUnknown
	}
	sessions, err := tx.QueryContext(ctx, `SELECT token_hash FROM auth_sessions WHERE user_id=$1 FOR UPDATE NOWAIT`, user)
	if err != nil {
		return err
	}
	var sessionCount int64
	for sessions.Next() {
		var hash string
		if err = sessions.Scan(&hash); err != nil {
			sessions.Close()
			return err
		}
		sessionCount++
	}
	if err = sessions.Err(); err != nil {
		sessions.Close()
		return err
	}
	sessions.Close()
	if active {
		result, e := tx.ExecContext(ctx, `UPDATE users SET is_active=FALSE WHERE id=$1 AND is_active`, user)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil || n != 1 {
			return errEvidenceIntentUnknown
		}
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM auth_sessions WHERE user_id=$1`, user)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != sessionCount {
		return errEvidenceIntentUnknown
	}
	// The operation ID and processed timestamp are durable with the member
	// change. This timestamp is not the PostgreSQL commit timestamp.
	var completionIDBytes [16]byte
	if _, err = rand.Read(completionIDBytes[:]); err != nil {
		return errEvidenceIntentUnknown
	}
	completionID := hex.EncodeToString(completionIDBytes[:])
	result, err = tx.ExecContext(ctx, `INSERT INTO evidence_operation_namespace(operation_id,owner_user_id,source,request_operation_id) VALUES($1,$2,'withdrawal_completion',$3)`, completionID, user, req)
	if err != nil {
		return errEvidenceIntentUnknown
	}
	n, err = result.RowsAffected()
	if err != nil || n != 1 {
		return errEvidenceIntentUnknown
	}
	var namespaceOK bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM evidence_operation_namespace WHERE operation_id=$1 AND owner_user_id=$2 AND source='withdrawal_completion' AND request_operation_id=$3)`, completionID, user, req).Scan(&namespaceOK); err != nil || !namespaceOK {
		return errEvidenceIntentUnknown
	}
	var processedAt time.Time
	if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&processedAt); err != nil || processedAt.Before(eligible) {
		return errEvidenceIntentUnknown
	}
	result, err = tx.ExecContext(ctx, `INSERT INTO withdrawal_completion_candidates(user_id,request_operation_id,confirmation_operation_id,completion_operation_id,owner_id,ledger_id,admission_generation,admission_digest,processed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, user, req, op, completionID, owner, ledger, gen, digest, processedAt)
	if err != nil {
		return errEvidenceIntentUnknown
	}
	n, err = result.RowsAffected()
	if err != nil || n != 1 {
		return errEvidenceIntentUnknown
	}
	result, err = tx.ExecContext(ctx, `UPDATE withdrawal_requests SET completed_at=$2 WHERE user_id=$1 AND completed_at IS NULL`, user, processedAt)
	if err != nil {
		return err
	}
	n, err = result.RowsAffected()
	if err != nil || n != 1 {
		return errEvidenceIntentUnknown
	}
	var remaining int64
	var finalActive bool
	var finalCompleted sql.NullTime
	if err = tx.QueryRowContext(ctx, `SELECT u.is_active,w.completed_at,(SELECT count(*) FROM auth_sessions s WHERE s.user_id=u.id) FROM users u JOIN withdrawal_requests w ON w.user_id=u.id WHERE u.id=$1`, user).Scan(&finalActive, &finalCompleted, &remaining); err != nil || finalActive || !finalCompleted.Valid || !finalCompleted.Time.Equal(processedAt) || remaining != 0 {
		return errEvidenceIntentUnknown
	}
	var receiptOK bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM withdrawal_completion_candidates WHERE user_id=$1 AND request_operation_id=$2 AND confirmation_operation_id=$3 AND completion_operation_id=$4 AND owner_id=$5 AND ledger_id=$6 AND admission_generation=$7 AND admission_digest=$8 AND processed_at=$9)`, user, req, op, completionID, owner, ledger, gen, digest, processedAt).Scan(&receiptOK); err != nil || !receiptOK {
		return errEvidenceIntentUnknown
	}
	return tx.Commit()
}
