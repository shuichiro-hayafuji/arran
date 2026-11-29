package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

var _ identity.AIConsentStore = (*Repository)(nil)

func consentOwner(ctx context.Context, userID int64) error {
	if userID <= 0 || identity.UserID(ctx) != userID {
		return identity.ErrInvalidUser
	}
	return ctx.Err()
}

// lockConsentPolicy prevents a policy update from overtaking admission.
func lockConsentPolicy(ctx context.Context, tx *sql.Tx, version string) error {
	var locked bool
	if err := tx.QueryRowContext(ctx, `SELECT singleton FROM ai_consent_policy_lock WHERE singleton=TRUE FOR SHARE`).Scan(&locked); err != nil {
		return err
	}
	var current sql.NullString
	var description sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT version,description FROM ai_consent_policy WHERE singleton=TRUE`).Scan(&current, &description); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return identity.ErrConsentRequired
		}
		return err
	}
	if !current.Valid || current.String == "" || current.String != version || !description.Valid || description.String == "" {
		return identity.ErrConsentRequired
	}
	return nil
}

func (r *Repository) ConsentStatus(ctx context.Context, userID int64, version string) (identity.AIConsentStatus, error) {
	if err := consentOwner(ctx, userID); err != nil {
		return identity.AIConsentStatus{}, err
	}
	var status identity.AIConsentStatus
	err := r.db.DB.QueryRowContext(ctx, `SELECT p.version,p.description,
		COALESCE(c.granted_version=p.version AND NOT c.withdrawal_pending,FALSE),
		COALESCE(c.withdrawal_pending,FALSE), COALESCE(c.consent_generation,0)
		FROM ai_consent_policy p LEFT JOIN ai_user_consents c ON c.user_id=$1
		WHERE p.singleton=TRUE AND p.version=$2 AND p.description IS NOT NULL`, userID, version).Scan(
		&status.Version, &status.Description, &status.Granted, &status.WithdrawalPending, &status.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.AIConsentStatus{}, identity.ErrConsentRequired
	}
	return status, err
}

// lockConsentUser serializes the first grant, admission and withdrawal even
// before a consent row exists. Missing users never acquire a consent record.
func lockConsentUser(ctx context.Context, tx *sql.Tx, userID int64) error {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=$1 FOR UPDATE`, userID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.ErrInvalidUser
	}
	return err
}

func (r *Repository) GrantConsent(ctx context.Context, userID int64, version string) error {
	if err := consentOwner(ctx, userID); err != nil {
		return err
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockConsentPolicy(ctx, tx, version); err != nil {
		return err
	}
	if err = lockConsentUser(ctx, tx, userID); err != nil {
		return err
	}
	if err = lockActiveWithdrawalUser(ctx, tx, userID); err != nil {
		return err
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT withdrawal_pending FROM ai_user_consents WHERE user_id=$1`, userID).Scan(&pending)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if pending {
		return identity.ErrConsentRequired
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO ai_user_consents(user_id,granted_version) VALUES($1,$2)
		ON CONFLICT(user_id) DO UPDATE SET granted_version=EXCLUDED.granted_version,updated_at=CURRENT_TIMESTAMP`, userID, version)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// GrantConsentAtGeneration only grants the policy state displayed before this
// request. The database function rejects stale generations after withdrawal.
func (r *Repository) GrantConsentAtGeneration(ctx context.Context, userID int64, version string, generation int64) error {
	if err := consentOwner(ctx, userID); err != nil {
		return err
	}
	if generation < 0 {
		return identity.ErrConsentRequired
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockConsentPolicy(ctx, tx, version); err != nil {
		return err
	}
	if err = lockConsentUser(ctx, tx, userID); err != nil {
		return err
	}
	if err = lockActiveWithdrawalUser(ctx, tx, userID); err != nil {
		return err
	}
	var accepted bool
	if err = tx.QueryRowContext(ctx, `SELECT ai_consent_grant_generation($1,$2,$3)`, userID, version, generation).Scan(&accepted); err != nil {
		return err
	}
	if !accepted {
		return identity.ErrConsentRequired
	}
	return tx.Commit()
}

func (r *Repository) WithConsent(ctx context.Context, userID int64, version string, fn func(context.Context) error) error {
	if err := consentOwner(ctx, userID); err != nil {
		return err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	id := hex.EncodeToString(random[:])
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockConsentPolicy(ctx, tx, version); err != nil {
		return err
	}
	if err = lockConsentUser(ctx, tx, userID); err != nil {
		return err
	}
	var grant sql.NullString
	if err = lockActiveWithdrawalUser(ctx, tx, userID); err != nil {
		return err
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT granted_version,withdrawal_pending FROM ai_user_consents WHERE user_id=$1`, userID).Scan(&grant, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.ErrConsentRequired
	}
	if err != nil {
		return err
	}
	if pending || !grant.Valid || grant.String != version {
		return identity.ErrConsentRequired
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO ai_consent_inflight(id,user_id,version) VALUES($1,$2,$3)`, id, userID, version)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("AI consent admission marker unavailable")
	}
	if identity.UsageTrackingRequired(ctx) {
		// The accounting marker and consent admission commit together, before
		// the callback can start any external request. A lost commit response
		// never authorizes the callback.
		result, err = tx.ExecContext(ctx, `INSERT INTO ai_usage_operations(user_id,operation_id,send_state) VALUES($1,$2,'sending')`, userID, id)
		if err != nil {
			return err
		}
		count, err = result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return errors.New("AI accounting admission marker unavailable")
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if identity.UsageTrackingRequired(ctx) {
		ctx = identity.WithUsageOperation(ctx, id)
	}
	// On any uncertain outcome the marker remains, including callback errors,
	// process termination and failures while clearing it.
	if err = fn(ctx); err != nil {
		return err
	}
	cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err = r.db.DB.ExecContext(cleanup, `DELETE FROM ai_consent_inflight WHERE id=$1 AND user_id=$2`, id, userID)
	if err != nil {
		return err
	}
	count, err = result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("AI send completion marker missing")
	}
	return nil
}

// beginConsentWithdrawal records withdrawal before waiting. Calls that overlap
// while this state is pending share one withdrawal generation.
func (r *Repository) beginConsentWithdrawal(ctx context.Context, userID int64) error {
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockConsentUser(ctx, tx, userID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `SELECT ai_consent_begin_withdrawal($1)`, userID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// finishConsentWithdrawal clears the current pending state once no sends remain.
// A later withdrawal may set pending again before an older caller observes it;
// the older caller then waits for the later withdrawal as well.
func (r *Repository) finishConsentWithdrawal(ctx context.Context, userID int64) (bool, error) {
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = lockConsentUser(ctx, tx, userID); err != nil {
		return false, err
	}
	var pending bool
	if err = tx.QueryRowContext(ctx, `SELECT withdrawal_pending FROM ai_user_consents WHERE user_id=$1`, userID).Scan(&pending); err != nil {
		return false, err
	}
	verified, err := validateConsentCandidates(ctx, tx, userID, "", false)
	if err != nil {
		return false, err
	}
	if !verified {
		return false, nil
	}
	var missingDrain bool
	if tx.QueryRowContext(ctx, `SELECT consent_has_unverified_candidate($1)`, userID).Scan(&missingDrain) != nil {
		return false, errEvidenceIntentUnknown
	}
	if missingDrain {
		return false, nil
	}
	if !pending {
		return true, tx.Commit()
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM ai_consent_inflight WHERE user_id=$1`, userID).Scan(&count); err != nil {
		return false, err
	}
	if count != 0 {
		return false, nil
	}
	// A local witness is validated structurally; external authority remains unproven.
	verified, err = validateConsentCandidates(ctx, tx, userID, "", false)
	if err != nil {
		return false, err
	}
	if !verified {
		return false, nil
	}
	var cleared bool
	if err = tx.QueryRowContext(ctx, `SELECT ai_consent_finish_withdrawal($1)`, userID).Scan(&cleared); err != nil || !cleared {
		return false, errEvidenceIntentUnknown
	}
	var saved bool
	if tx.QueryRowContext(ctx, `SELECT granted_version IS NULL AND NOT withdrawal_pending FROM ai_user_consents WHERE user_id=$1`, userID).Scan(&saved) != nil || !saved {
		return false, errEvidenceIntentUnknown
	}
	verified, err = validateConsentCandidates(ctx, tx, userID, "", false)
	if err != nil || !verified {
		return false, errEvidenceIntentUnknown
	}
	return true, tx.Commit()
}

func (r *Repository) WithdrawConsent(ctx context.Context, userID int64) error {
	if err := consentOwner(ctx, userID); err != nil {
		return err
	}
	if err := r.beginConsentWithdrawal(ctx, userID); err != nil {
		return err
	}
	for {
		done, err := r.finishConsentWithdrawal(ctx, userID)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// validateConsentCandidates verifies the whole immutable local intent and its
// witness. A successful result is not proof of an external writer or table.
func validateConsentCandidates(ctx context.Context, tx *sql.Tx, user int64, operation string, acceptPrepared bool) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.owner_id,c.ledger_id,c.operation_id,c.policy_version,i.owner_id,i.ledger_id,i.kind,i.policy_version,i.format_version,i.related_operation_id,i.state,i.attempt_generation,i.attempt_previous,i.attempt_digest,i.event_generation,i.event_digest,n.operation_id,n.owner_user_id,n.source,n.request_operation_id FROM consent_withdrawal_candidates c LEFT JOIN evidence_intents i ON i.user_id=c.user_id AND i.operation_id=c.operation_id LEFT JOIN evidence_operation_namespace n ON n.operation_id=c.operation_id WHERE c.user_id=$1 AND ($2='' OR c.operation_id=$2)`, user, operation)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		var owner, ledger, op, policy string
		var io, il, kind, ip, state, prev, digest, eventDigest, nsOp, source, req sql.NullString
		var format, gen, eventGen, nsOwner sql.NullInt64
		var related sql.NullString
		if rows.Scan(&owner, &ledger, &op, &policy, &io, &il, &kind, &ip, &format, &related, &state, &gen, &prev, &digest, &eventGen, &eventDigest, &nsOp, &nsOwner, &source, &req) != nil {
			return false, errEvidenceIntentUnknown
		}
		if !io.Valid || io.String != owner || !il.Valid || il.String != ledger || !kind.Valid || kind.String != "consent_withdrawn" || !ip.Valid || ip.String != policy || !format.Valid || format.Int64 != 1 || related.Valid || !nsOp.Valid || nsOp.String != op || !nsOwner.Valid || nsOwner.Int64 != user || !source.Valid || source.String != "intent" || !req.Valid || req.String != "" {
			return false, errEvidenceIntentUnknown
		}
		if !state.Valid {
			return false, errEvidenceIntentUnknown
		}
		if state.String == "prepared" {
			if eventGen.Valid || eventDigest.Valid {
				return false, errEvidenceIntentUnknown
			}
			if !gen.Valid && !prev.Valid && !digest.Valid {
				if !acceptPrepared {
					return false, nil
				}
				continue
			}
		} else if state.String != "witnessed" || !eventGen.Valid || !eventDigest.Valid || !gen.Valid || eventGen.Int64 != gen.Int64 || !digest.Valid || eventDigest.String != digest.String {
			return false, errEvidenceIntentUnknown
		}
		if !gen.Valid || gen.Int64 <= 0 || !prev.Valid || !digest.Valid {
			return false, errEvidenceIntentUnknown
		}
		e := restoreevidence.Entry{LedgerID: ledger, OwnerID: owner, OperationID: op, Kind: "consent_withdrawn", PolicyVersion: policy, Generation: uint64(gen.Int64), Previous: prev.String, Digest: digest.String}
		if !lowerHexDigest.MatchString(e.Digest) || (e.Generation == 1 && e.Previous != "") || (e.Generation > 1 && !lowerHexDigest.MatchString(e.Previous)) || restoreevidence.Digest(e) != e.Digest {
			return false, errEvidenceIntentUnknown
		}
		if state.String == "prepared" && !acceptPrepared {
			return false, nil
		}
	}
	if operation != "" && count != 1 {
		return false, errEvidenceIntentUnknown
	}
	if rows.Err() != nil {
		return false, rows.Err()
	}
	return true, nil
}
