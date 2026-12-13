package postgres

import (
	"context"
	"database/sql"
	"errors"
)

// beginConsentWithdrawalCandidate is unconnected to the app. A local candidate
// does not prove that an external record exists or authorize an AI request.
func (r *Repository) beginConsentWithdrawalCandidate(ctx context.Context, user int64, ledger, operation, version string) error {
	if r == nil || r.db == nil || consentOwner(ctx, user) != nil || !evidenceIDPattern.MatchString(ledger) || !evidenceIDPattern.MatchString(operation) || version == "" {
		return errEvidenceIntentUnknown
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	var lock bool
	if tx.QueryRowContext(ctx, `SELECT singleton FROM ai_consent_policy_lock WHERE singleton=TRUE FOR SHARE`).Scan(&lock) != nil {
		return errEvidenceIntentUnknown
	}
	var owner string
	var active bool
	if tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1 FOR UPDATE`, user).Scan(&owner, &active) != nil || !evidenceIDPattern.MatchString(owner) {
		return errEvidenceIntentUnknown
	}
	// Applies to both new and retried legacy candidates; coexistence with an
	// external-first intent must never resume through the old path.
	var external bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM consent_external_intents WHERE user_id=$1)`, user).Scan(&external) != nil || external {
		return errEvidenceIntentUnknown
	}
	var storedOwner, storedLedger, storedVersion, requestedVersion string
	err = tx.QueryRowContext(ctx, `SELECT owner_id,ledger_id,policy_version,requested_policy_version FROM consent_withdrawal_candidates WHERE user_id=$1 AND operation_id=$2`, user, operation).Scan(&storedOwner, &storedLedger, &storedVersion, &requestedVersion)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return errEvidenceIntentUnknown
	}
	if exists && (storedOwner != owner || storedLedger != ledger || requestedVersion != version) {
		return errEvidenceIntentUnknown
	}
	if !exists {
		if !active {
			return errEvidenceIntentUnknown
		}
		// The active policy may have advanced since the user's last grant.
		// Record the actual granted version if present; otherwise retain the
		// supplied known version as the withdrawal event's policy context.
		storedVersion = version
		var granted sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT granted_version FROM ai_user_consents WHERE user_id=$1`, user).Scan(&granted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return errEvidenceIntentUnknown
		}
		if granted.Valid {
			storedVersion = granted.String
		}
		var known bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ai_consent_policy_versions WHERE version=$1) AND EXISTS(SELECT 1 FROM ai_consent_policy_versions WHERE version=$2)`, storedVersion, version).Scan(&known) != nil || !known {
			return errEvidenceIntentUnknown
		}
		var other bool
		if tx.QueryRowContext(ctx, `SELECT consent_has_unverified_candidate($1)`, user).Scan(&other) != nil || other {
			return errEvidenceIntentUnknown
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,operation_id,owner_id,ledger_id,kind,policy_version) VALUES($1,$2,$3,$4,'consent_withdrawn',$5) ON CONFLICT DO NOTHING`, user, operation, owner, ledger, storedVersion)
		if err != nil {
			return errEvidenceIntentUnknown
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return errEvidenceIntentUnknown
		}
		result, err = tx.ExecContext(ctx, `INSERT INTO consent_withdrawal_candidates(user_id,operation_id,owner_id,ledger_id,policy_version,requested_policy_version) VALUES($1,$2,$3,$4,$5,$6)`, user, operation, owner, ledger, storedVersion, version)
		if err != nil {
			return errEvidenceIntentUnknown
		}
		n, err = result.RowsAffected()
		if err != nil || n != 1 {
			return errEvidenceIntentUnknown
		}
		result, err = tx.ExecContext(ctx, `INSERT INTO ai_user_consents(user_id,granted_version,withdrawal_pending) VALUES($1,NULL,TRUE) ON CONFLICT(user_id) DO UPDATE SET granted_version=NULL,withdrawal_pending=TRUE,updated_at=CURRENT_TIMESTAMP`, user)
		if err != nil {
			return errEvidenceIntentUnknown
		}
		n, err = result.RowsAffected()
		if err != nil || n != 1 {
			return errEvidenceIntentUnknown
		}
	}
	var valid bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM consent_withdrawal_candidates c JOIN evidence_intents i ON i.user_id=c.user_id AND i.operation_id=c.operation_id JOIN evidence_operation_namespace n ON n.operation_id=c.operation_id AND n.owner_user_id=c.user_id AND n.source='intent' AND n.request_operation_id='' WHERE c.user_id=$1 AND c.operation_id=$2 AND c.owner_id=$3 AND c.ledger_id=$4 AND c.policy_version=$5 AND c.requested_policy_version=$6 AND i.owner_id=c.owner_id AND i.ledger_id=c.ledger_id AND i.kind='consent_withdrawn' AND i.policy_version=c.policy_version AND i.format_version=1 AND i.related_operation_id IS NULL AND i.state IN ('prepared','witnessed'))`, user, operation, owner, ledger, storedVersion, version).Scan(&valid)
	if err != nil || !valid {
		return errEvidenceIntentUnknown
	}
	var state string
	if tx.QueryRowContext(ctx, `SELECT state FROM evidence_intents WHERE user_id=$1 AND operation_id=$2`, user, operation).Scan(&state) != nil {
		return errEvidenceIntentUnknown
	}
	if !exists || state == "prepared" {
		if tx.QueryRowContext(ctx, `SELECT granted_version IS NULL AND withdrawal_pending FROM ai_user_consents WHERE user_id=$1`, user).Scan(&valid) != nil || !valid {
			return errEvidenceIntentUnknown
		}
	}
	checked, err := validateConsentCandidates(ctx, tx, user, operation, true)
	if err != nil || !checked {
		return errEvidenceIntentUnknown
	}

	if tx.Commit() != nil {
		return errEvidenceIntentUnknown
	}
	return nil
}
