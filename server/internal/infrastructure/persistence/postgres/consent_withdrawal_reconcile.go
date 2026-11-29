package postgres

import (
	"context"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type consentWithdrawalCandidateResult struct {
	Witnessed    bool
	DrainPending bool
}
type consentDrainAuthority interface {
	ConfirmConsentDrain(context.Context, evidenceflow.Lease, restoreevidence.Entry) (bool, error)
}

// reconcileConsentWithdrawalCandidate is unconnected to the runtime app.
// Witnessed describes the historical operation, not the current consent.
func (r *Repository) reconcileConsentWithdrawalCandidate(ctx context.Context, user int64, ledger, operation, requestedVersion string, authority evidenceflow.Authority) (consentWithdrawalCandidateResult, error) {
	drainAuthority, ok := authority.(consentDrainAuthority)
	if !ok || consentOwner(ctx, user) != nil {
		return consentWithdrawalCandidateResult{}, errEvidenceIntentUnknown
	}
	if err := r.beginConsentWithdrawalCandidate(ctx, user, ledger, operation, requestedVersion); err != nil {
		return consentWithdrawalCandidateResult{}, errEvidenceIntentUnknown
	}
	var owner string
	if r.db.DB.QueryRowContext(ctx, `SELECT owner_id FROM consent_withdrawal_candidates WHERE user_id=$1 AND operation_id=$2 AND ledger_id=$3 AND requested_policy_version=$4`, user, operation, ledger, requestedVersion).Scan(&owner) != nil {
		return consentWithdrawalCandidateResult{}, errEvidenceIntentUnknown
	}
	result := consentWithdrawalCandidateResult{}
	err := evidenceflow.ResumeWithWitnessCheck(ctx, evidenceJournal{repo: r}, authority, owner, operation, func(ctx context.Context, lease evidenceflow.Lease, event restoreevidence.Entry) error {
		// The state is informative only. No local receipt can atomically prove
		// that the external lease remained valid through a PostgreSQL commit.
		if _, err := drainAuthority.ConfirmConsentDrain(ctx, lease, event); err != nil {
			return errEvidenceIntentUnknown
		}
		result = consentWithdrawalCandidateResult{Witnessed: true, DrainPending: true}
		return nil
	})
	if err != nil {
		return consentWithdrawalCandidateResult{}, err
	}
	return result, nil
}
