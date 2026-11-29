package postgres

import (
	"context"
	"sync"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

// evidenceWriterSession is intentionally internal and unconnected. In
// particular, successful reconciliation is not authority to release a lease,
// expose an RPC, send AI traffic, or activate account withdrawal.
type evidenceWriterSession interface {
	evidenceflow.WithdrawalAuthority
	evidenceflow.AdmissionAuthority
	evidenceflow.CompletionAuthority
}

type evidenceWriterCandidate struct {
	repo     *Repository
	v1       evidenceflow.Authority
	acquire  func(context.Context, string) (evidenceWriterSession, error)
	mu       sync.Mutex
	sessions map[string]evidenceWriterSession
}

// session runs only under mu. An ambiguous acquire permanently holds this
// process closed for the ledger; it must never silently create another lease.
func (w *evidenceWriterCandidate) session(ctx context.Context, ledger string) (evidenceWriterSession, error) {
	if w.sessions == nil {
		w.sessions = make(map[string]evidenceWriterSession)
	}
	s, exists := w.sessions[ledger]
	if !exists {
		w.sessions[ledger] = nil
		var err error
		s, err = w.acquire(ctx, ledger)
		if err != nil || s == nil {
			return nil, errEvidenceIntentUnknown
		}
		w.sessions[ledger] = s
	}
	if s == nil || s.Valid(ctx) != nil {
		return nil, errEvidenceIntentUnknown
	}
	return s, nil
}

// reconcile uses a trusted in-process identity context, not an authentication
// mechanism. No runtime or public endpoint may call this candidate until its
// caller and the external writer exclusion have been independently secured.
// owner, ledger, event data and lease are never accepted from the caller.
func (w *evidenceWriterCandidate) reconcile(ctx context.Context, kind, operation string) error {
	if w == nil || w.repo == nil || ctx == nil || identity.UserID(ctx) <= 0 || !evidenceIDPattern.MatchString(operation) {
		return errEvidenceIntentUnknown
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	user := identity.UserID(ctx)
	var owner string
	if w.repo.db.DB.QueryRowContext(ctx, `SELECT evidence_owner_id FROM users WHERE id=$1`, user).Scan(&owner) != nil || !evidenceIDPattern.MatchString(owner) {
		return errEvidenceIntentUnknown
	}
	switch kind {
	case "consent_granted", "send_started", "send_completed", "consent_withdrawn":
		if w.v1 == nil {
			return errEvidenceIntentUnknown
		}
		in, err := (evidenceJournal{repo: w.repo}).Load(ctx, owner, operation)
		if err != nil || in.Expected.Kind != kind {
			return errEvidenceIntentUnknown
		}
		// A retained or ambiguous v2-v4 lease prevents the independent v1
		// authority from acquiring this same ledger, not other ledgers.
		if _, retained := w.sessions[in.Expected.LedgerID]; retained {
			return errEvidenceIntentUnknown
		}
		if kind == "consent_withdrawn" {
			var version string
			if w.repo.db.DB.QueryRowContext(ctx, `SELECT requested_policy_version FROM consent_withdrawal_candidates WHERE user_id=$1 AND operation_id=$2 AND owner_id=$3 AND ledger_id=$4`, user, operation, owner, in.Expected.LedgerID).Scan(&version) != nil {
				return errEvidenceIntentUnknown
			}
			_, err = w.repo.reconcileConsentWithdrawalCandidate(ctx, user, in.Expected.LedgerID, operation, version, w.v1)
			return err
		}
		return evidenceflow.Resume(ctx, evidenceJournal{repo: w.repo}, w.v1, owner, operation)
	case "withdrawal_requested":
		if w.acquire == nil {
			return errEvidenceIntentUnknown
		}
		j := w.repo.WithdrawalJournal()
		in, err := j.LoadWithdrawal(ctx, owner, operation)
		if err != nil || in.Expected.Kind != kind {
			return errEvidenceIntentUnknown
		}
		session, err := w.session(ctx, in.Expected.LedgerID)
		if err != nil || session == nil {
			return errEvidenceIntentUnknown
		}
		return evidenceflow.ReconcileWithdrawal(ctx, j, session, owner, operation)
	case "withdrawal_admission":
		if w.acquire == nil {
			return errEvidenceIntentUnknown
		}
		j := w.repo.AdmissionJournal()
		in, err := j.LoadAdmission(ctx, owner, operation)
		if err != nil {
			return errEvidenceIntentUnknown
		}
		session, err := w.session(ctx, in.Expected.LedgerID)
		if err != nil || session == nil {
			return errEvidenceIntentUnknown
		}
		return evidenceflow.ReconcileAdmission(ctx, j, session, owner, operation)
	case "withdrawal_completion":
		if w.acquire == nil {
			return errEvidenceIntentUnknown
		}
		j := w.repo.CompletionJournal()
		in, err := j.LoadCompletion(ctx, owner, operation)
		if err != nil {
			return errEvidenceIntentUnknown
		}
		session, err := w.session(ctx, in.Expected.LedgerID)
		if err != nil || session == nil {
			return errEvidenceIntentUnknown
		}
		return evidenceflow.ReconcileCompletion(ctx, j, session, owner, operation)
	default:
		return errEvidenceIntentUnknown
	}
}
