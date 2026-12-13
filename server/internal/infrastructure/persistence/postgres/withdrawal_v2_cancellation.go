package postgres

import (
	"context"
	"database/sql"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

// cancelUnboundWithdrawalV2 is disconnected from all runtime entry points.
// It only fences the local bind path; external writers, authority integrity,
// consent revocations and stale deployments require separate proof before use.
// The intent and operation ID remain permanently reserved. Cancellation is not
// acceptance, does not touch receipts, and currently does not allow reapplying.
func (r *Repository) cancelUnboundWithdrawalV2(ctx context.Context, p withdrawalV2Payload) error {
	user := identity.UserID(ctx)
	if r == nil || user <= 0 || p.Kind != "withdrawal_requested" || !validWithdrawalV2Payload(p) {
		return errEvidenceIntentUnknown
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	var owner string
	if err = tx.QueryRowContext(ctx, `SELECT evidence_owner_id FROM users WHERE id=$1 FOR NO KEY UPDATE`, user).Scan(&owner); err != nil || owner != p.OwnerID {
		return errEvidenceIntentUnknown
	}
	got, attempt, err := readWithdrawalV2AttemptIncludingCancelled(ctx, tx, user, owner, p.OperationID, true, true)
	if err != nil || got != p || attempt != nil {
		return errEvidenceIntentUnknown
	}
	var source string
	var blocked, cancelled bool
	if err = tx.QueryRowContext(ctx, `SELECT preparation_source, EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=$1) OR EXISTS(SELECT 1 FROM evidence_intents WHERE user_id=$1 AND request_operation_id=$2), EXISTS(SELECT 1 FROM withdrawal_v2_cancellations WHERE user_id=$1 AND operation_id=$2) FROM evidence_intents WHERE user_id=$1 AND operation_id=$2`, user, p.OperationID).Scan(&source, &blocked, &cancelled); err != nil || source != "db_boundary" {
		return errEvidenceIntentUnknown
	}
	// Existing cancellation confirms only the past operation; it does not
	// assert that the current owner is eligible to resume normal work.
	if !cancelled {
		if blocked {
			return errEvidenceIntentUnknown
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO withdrawal_v2_cancellations(user_id,operation_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, user, p.OperationID)
		if err != nil {
			return errEvidenceIntentUnknown
		}
		count, err := result.RowsAffected()
		if err != nil || count != 1 {
			return errEvidenceIntentUnknown
		}
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM withdrawal_v2_cancellations WHERE user_id=$1 AND operation_id=$2)`, user, p.OperationID).Scan(&cancelled); err != nil || !cancelled {
			return errEvidenceIntentUnknown
		}
	}

	if err = tx.Commit(); err != nil {
		return errEvidenceIntentUnknown
	}
	return nil
}
