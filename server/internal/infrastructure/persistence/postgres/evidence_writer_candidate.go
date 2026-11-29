package postgres

import (
	"context"
	"sync"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// evidenceWriterSession is intentionally internal and unconnected. In
// particular, successful reconciliation is not authority to release a lease,
// expose an RPC, send AI traffic, or activate account withdrawal.
type evidenceWriterSession interface {
	evidenceflow.WithdrawalAuthority
	evidenceflow.AdmissionAuthority
	evidenceflow.CompletionAuthority
	V1Authority() evidenceflow.Authority
}

type evidenceWriterCandidate struct {
	repo     *Repository
	acquire  func(context.Context, string) (evidenceWriterSession, error)
	mu       sync.Mutex
	sessions map[string]evidenceWriterSession
}

// pendingV1Guard is a local fail-closed check, not a cross-system fence. A DB
// disconnect after the read can still race an in-flight external transaction.
type pendingV1Guard struct {
	evidenceflow.Authority
	repo *Repository
	user int64
}

func (g pendingV1Guard) Append(ctx context.Context, lease evidenceflow.Lease, head restoreevidence.Head, event restoreevidence.Entry) error {
	if event.Kind == "consent_granted" || event.Kind == "send_started" {
		var blocked bool
		err := g.repo.db.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM consent_withdrawal_candidates WHERE user_id=$1 AND owner_id=$2)`, g.user, event.OwnerID).Scan(&blocked)
		if err != nil || blocked {
			return errEvidenceIntentUnknown
		}
	}
	return g.Authority.Append(ctx, lease, head, event)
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
		if w.acquire == nil {
			return errEvidenceIntentUnknown
		}
		in, err := (evidenceJournal{repo: w.repo}).Load(ctx, owner, operation)
		if err != nil || in.Expected.Kind != kind {
			return errEvidenceIntentUnknown
		}
		var version string
		if kind == "consent_withdrawn" && w.repo.db.DB.QueryRowContext(ctx, `SELECT requested_policy_version FROM consent_withdrawal_candidates c WHERE c.user_id=$1 AND c.operation_id=$2 AND c.owner_id=$3 AND c.ledger_id=$4 AND NOT EXISTS (SELECT 1 FROM consent_external_intents e WHERE e.user_id=c.user_id)`, user, operation, owner, in.Expected.LedgerID).Scan(&version) != nil {
			return errEvidenceIntentUnknown
		}
		s, err := w.session(ctx, in.Expected.LedgerID)
		if err != nil || s == nil {
			return errEvidenceIntentUnknown
		}
		if kind == "consent_withdrawn" {
			_, err = w.repo.reconcileConsentWithdrawalCandidate(ctx, user, in.Expected.LedgerID, operation, version, s.V1Authority())
			return err
		}
		return evidenceflow.Resume(ctx, evidenceJournal{repo: w.repo}, pendingV1Guard{Authority: s.V1Authority(), repo: w.repo, user: user}, owner, operation)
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
