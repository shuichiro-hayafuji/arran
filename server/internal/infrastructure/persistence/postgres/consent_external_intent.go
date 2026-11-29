package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// errConsentExternalNotAccepted is returned even after a successful external
// witness: neither preparation nor this candidate is a withdrawal acceptance.
var errConsentExternalNotAccepted = errors.New("external consent intent is not accepted")

type consentStopAuthority interface {
	ConfirmConsentStop(context.Context, evidenceflow.Lease, restoreevidence.Entry) error
}

// prepareConsentExternalIntent persists only immutable retry input. It neither
// updates consent nor creates a withdrawal candidate. No runtime calls it.
func (r *Repository) prepareConsentExternalIntent(ctx context.Context, user int64, ledger, operation, requested string) error {
	if r == nil || r.db == nil || consentOwner(ctx, user) != nil || !evidenceIDPattern.MatchString(ledger) || !evidenceIDPattern.MatchString(operation) || requested == "" {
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
	var blocked bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM consent_withdrawal_candidates WHERE user_id=$1) OR EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=$1)`, user).Scan(&blocked) != nil || blocked {
		return errEvidenceIntentUnknown
	}
	var storedOp, storedOwner, storedLedger, storedPolicy, storedRequested string
	err = tx.QueryRowContext(ctx, `SELECT operation_id,owner_id,ledger_id,policy_version,requested_policy_version FROM consent_external_intents WHERE user_id=$1`, user).Scan(&storedOp, &storedOwner, &storedLedger, &storedPolicy, &storedRequested)
	if errors.Is(err, sql.ErrNoRows) {
		if !active {
			return errEvidenceIntentUnknown
		}
		storedPolicy = requested
		var granted sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT granted_version FROM ai_user_consents WHERE user_id=$1`, user).Scan(&granted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return errEvidenceIntentUnknown
		}
		if granted.Valid {
			storedPolicy = granted.String
		}
		var known bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ai_consent_policy_versions WHERE version=$1) AND EXISTS(SELECT 1 FROM ai_consent_policy_versions WHERE version=$2)`, storedPolicy, requested).Scan(&known) != nil || !known {
			return errEvidenceIntentUnknown
		}
		res, e := tx.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,operation_id,owner_id,ledger_id,kind,policy_version) VALUES($1,$2,$3,$4,'consent_withdrawn',$5) ON CONFLICT DO NOTHING`, user, operation, owner, ledger, storedPolicy)
		if e != nil {
			return errEvidenceIntentUnknown
		}
		n, e := res.RowsAffected()
		if e != nil || n != 1 {
			return errEvidenceIntentUnknown
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO consent_external_intents(user_id,operation_id,owner_id,ledger_id,policy_version,requested_policy_version) VALUES($1,$2,$3,$4,$5,$6)`, user, operation, owner, ledger, storedPolicy, requested); e != nil {
			return errEvidenceIntentUnknown
		}
	} else if err != nil || storedOp != operation || storedOwner != owner || storedLedger != ledger || storedRequested != requested {
		return errEvidenceIntentUnknown
	}
	var valid bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM consent_external_intents c JOIN evidence_intents i ON i.user_id=c.user_id AND i.operation_id=c.operation_id JOIN evidence_operation_namespace n ON n.operation_id=c.operation_id WHERE c.user_id=$1 AND c.operation_id=$2 AND c.owner_id=$3 AND c.ledger_id=$4 AND c.policy_version=$5 AND c.requested_policy_version=$6 AND i.owner_id=c.owner_id AND i.ledger_id=c.ledger_id AND i.kind='consent_withdrawn' AND i.policy_version=c.policy_version AND i.format_version=1 AND i.related_operation_id IS NULL AND i.state IN ('prepared','witnessed') AND n.owner_user_id=c.user_id AND n.source='intent' AND n.request_operation_id='')`, user, operation, owner, ledger, storedPolicy, requested).Scan(&valid) != nil || !valid {
		return errEvidenceIntentUnknown
	}
	if tx.Commit() != nil {
		return errEvidenceIntentUnknown
	}
	return nil
}

// reconcileConsentExternalIntent never returns acceptance, even if the exact
// evidence was witnessed. Runtime authentication, old-writer exclusion, IAM,
// marker migration and the later DB acceptance boundary are not implemented.
func (w *evidenceWriterCandidate) reconcileConsentExternalIntent(ctx context.Context, operation string) error {
	if w == nil || w.repo == nil || ctx == nil || identity.UserID(ctx) <= 0 || !evidenceIDPattern.MatchString(operation) || w.acquire == nil {
		return errEvidenceIntentUnknown
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	user := identity.UserID(ctx)
	var owner, ledger string
	if w.repo.db.DB.QueryRowContext(ctx, `SELECT c.owner_id,c.ledger_id FROM consent_external_intents c JOIN users u ON u.id=c.user_id AND u.evidence_owner_id=c.owner_id JOIN evidence_intents i ON i.user_id=c.user_id AND i.operation_id=c.operation_id AND i.owner_id=c.owner_id AND i.ledger_id=c.ledger_id AND i.kind='consent_withdrawn' AND i.policy_version=c.policy_version AND i.format_version=1 AND i.related_operation_id IS NULL JOIN evidence_operation_namespace n ON n.operation_id=c.operation_id AND n.owner_user_id=c.user_id AND n.source='intent' AND n.request_operation_id='' WHERE c.user_id=$1 AND c.operation_id=$2 AND NOT EXISTS(SELECT 1 FROM consent_withdrawal_candidates legacy WHERE legacy.user_id=c.user_id) AND NOT EXISTS(SELECT 1 FROM withdrawal_requests wr WHERE wr.user_id=c.user_id)`, user, operation).Scan(&owner, &ledger) != nil {
		return errEvidenceIntentUnknown
	}
	s, err := w.session(ctx, ledger)
	if err != nil || s == nil {
		return errEvidenceIntentUnknown
	}
	authority := s.V1Authority()
	stop, ok := authority.(consentStopAuthority)
	if !ok || evidenceflow.ResumeWithWitnessCheck(ctx, evidenceJournal{repo: w.repo}, authority, owner, operation, stop.ConfirmConsentStop) != nil {
		return errEvidenceIntentUnknown
	}
	return errConsentExternalNotAccepted
}
