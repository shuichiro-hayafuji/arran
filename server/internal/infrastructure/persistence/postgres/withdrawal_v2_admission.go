package postgres

import (
	"context"
	"database/sql"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

// prepareWithdrawalV2Admission is a disconnected preparation candidate. It
// captures a DB timestamp while holding the batch boundary and owner locks. It
// does not reserve the user, stop later work, insert withdrawal_requests, or
// accept a withdrawal. Never use its result to run the batch or return success.
// The caller supplies a stable, server-generated operation ID for retries.
// A successful retry merely recovers the old payload; it says nothing about
// current health, ongoing work or whether an application can now accept it.
func (r *Repository) prepareWithdrawalV2Admission(ctx context.Context, userID int64, ledger, operation string) (withdrawalV2Payload, error) {
	if r == nil || userID <= 0 || identity.UserID(ctx) != userID || !evidenceIDPattern.MatchString(ledger) || !evidenceIDPattern.MatchString(operation) {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	if p, found, err := readBoundaryPreparation(ctx, r.db.DB, userID, ledger, operation); err != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	} else if found {
		return p, nil
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout='5s'`); err != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(1634890337,1)`); err != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	var active bool
	var owner string
	if err = tx.QueryRowContext(ctx, `SELECT is_active,evidence_owner_id FROM users WHERE id=$1 FOR NO KEY UPDATE`, userID).Scan(&active, &owner); err != nil || !evidenceIDPattern.MatchString(owner) {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	// Another same-ID call may have committed while we waited for the owner.
	if p, found, err := readBoundaryPreparation(ctx, tx, userID, ledger, operation); err != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	} else if found {
		if tx.Commit() != nil {
			return withdrawalV2Payload{}, errEvidenceIntentUnknown
		}
		return p, nil
	}
	if !active {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	var existingRequest bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=$1)`, userID).Scan(&existingRequest); err != nil || existingRequest {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	if withdrawalBatchReady(ctx, tx) != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	busy, err := withdrawalUnresolvedWork(ctx, tx, userID)
	if err != nil || busy {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	var requested time.Time
	if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&requested); err != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	requestedAt := requested.UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version,format_version,request_time_utc,preparation_source) VALUES($1,$2,$3,$4,'withdrawal_requested','',2,$5,'db_boundary') ON CONFLICT DO NOTHING`, userID, owner, ledger, operation, requestedAt)
	if err != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	count, err := result.RowsAffected()
	if err != nil || count < 0 || count > 1 {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	p, found, err := readBoundaryPreparation(ctx, tx, userID, ledger, operation)
	if err != nil || !found || p.OwnerID != owner || (count == 1 && p.RequestedAt != requestedAt) {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	if tx.Commit() != nil {
		return withdrawalV2Payload{}, errEvidenceIntentUnknown
	}
	return p, nil
}

// readBoundaryPreparation checks payload, owner and provenance in a single
// snapshot. found=false means only that this user's exact operation is absent;
// legacy, malformed and mismatched rows are errors, never new preparations.
func readBoundaryPreparation(ctx context.Context, q v2Queryer, userID int64, ledger, operation string) (withdrawalV2Payload, bool, error) {
	var p withdrawalV2Payload
	var owner, source, state, policy string
	var version int
	var related, requestRef sql.NullString
	err := q.QueryRowContext(ctx, `SELECT i.owner_id,i.ledger_id,i.operation_id,i.kind,i.request_time_utc,i.request_operation_id,i.related_operation_id,i.policy_version,i.format_version,i.state,i.preparation_source,u.evidence_owner_id FROM evidence_intents i JOIN users u ON u.id=i.user_id WHERE i.user_id=$1 AND i.operation_id=$2 AND NOT EXISTS (SELECT 1 FROM withdrawal_v2_cancellations c WHERE c.user_id=i.user_id AND c.operation_id=i.operation_id)`, userID, operation).Scan(&p.OwnerID, &p.LedgerID, &p.OperationID, &p.Kind, &p.RequestedAt, &requestRef, &related, &policy, &version, &state, &source, &owner)
	if err == sql.ErrNoRows {
		return withdrawalV2Payload{}, false, nil
	}
	if err != nil || requestRef.Valid || related.Valid || policy != "" || version != 2 || state != "prepared" || source != "db_boundary" || owner != p.OwnerID || p.LedgerID != ledger || p.OperationID != operation || p.Kind != "withdrawal_requested" || !validWithdrawalV2Payload(p) {
		return withdrawalV2Payload{}, false, errEvidenceIntentUnknown
	}
	return p, true, nil
}
