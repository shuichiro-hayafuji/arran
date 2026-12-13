package evidencebridge

import (
	"context"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceauthority"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// WithdrawalSession is an unconnected adapter for a single held lease. Its
// caller owns recovery and release. This does not establish AWS trust.
type WithdrawalSession struct {
	owner *Authority
	lease *evidenceauthority.Lease
	store restoreevidence.DynamoStore
}

func (a *Authority) AcquireWithdrawal(ctx context.Context, ledger string) (*WithdrawalSession, error) {
	if a == nil || ledger != a.ledger {
		return nil, evidenceflow.ErrUnconfirmed
	}
	lease, err := a.authority.Acquire(ctx)
	if err != nil || lease == nil {
		return nil, evidenceflow.ErrUnconfirmed
	}
	return &WithdrawalSession{owner: a, lease: lease, store: restoreevidence.DynamoStore{Client: lease.Client(), Table: a.table, LedgerID: a.ledger}}, nil
}

// V1Authority borrows the held lease for v1 reconciliation. The borrow's
// Release validates but never releases the shared lease. The caller must
// serialize use, retain the owning session and handle crash recovery.
func (s *WithdrawalSession) V1Authority() evidenceflow.Authority {
	return &borrowedV1Authority{session: s}
}

type borrowedV1Authority struct{ session *WithdrawalSession }
type borrowedV1Lease struct {
	owner *borrowedV1Authority
	v1    *session
}

func (l *borrowedV1Lease) Valid(ctx context.Context) error {
	if l == nil || l.owner == nil || l.owner.session == nil || l.v1 == nil {
		return evidenceflow.ErrUnconfirmed
	}
	return l.owner.session.Valid(ctx)
}
func (l *borrowedV1Lease) Release(ctx context.Context) error { return l.Valid(ctx) }
func (l *borrowedV1Lease) ConfirmOperation(ctx context.Context, e restoreevidence.Entry) (restoreevidence.Entry, error) {
	if l.Valid(ctx) != nil {
		return restoreevidence.Entry{}, evidenceflow.ErrUnconfirmed
	}
	return l.v1.ConfirmOperation(ctx, e)
}
func (a *borrowedV1Authority) Acquire(ctx context.Context, e restoreevidence.Entry) (evidenceflow.Lease, error) {
	if a == nil || a.session == nil || a.session.owner == nil || e.LedgerID != a.session.owner.ledger || a.session.Valid(ctx) != nil {
		return nil, evidenceflow.ErrUnconfirmed
	}
	return &borrowedV1Lease{owner: a, v1: &session{owner: a.session.owner, lease: a.session.lease, store: a.session.store}}, nil
}
func (a *borrowedV1Authority) unwrap(ctx context.Context, l evidenceflow.Lease) (*session, error) {
	b, ok := l.(*borrowedV1Lease)
	if !ok || b == nil || b.owner != a || b.Valid(ctx) != nil {
		return nil, evidenceflow.ErrUnconfirmed
	}
	return b.v1, nil
}
func (a *borrowedV1Authority) Lookup(ctx context.Context, l evidenceflow.Lease, e restoreevidence.Entry) (evidenceflow.Lookup, restoreevidence.Entry, error) {
	s, err := a.unwrap(ctx, l)
	if err != nil {
		return evidenceflow.Unknown, restoreevidence.Entry{}, err
	}
	return s.owner.Lookup(ctx, s, e)
}
func (a *borrowedV1Authority) Head(ctx context.Context, l evidenceflow.Lease) (restoreevidence.Head, error) {
	s, err := a.unwrap(ctx, l)
	if err != nil {
		return restoreevidence.Head{}, err
	}
	return s.owner.Head(ctx, s)
}
func (a *borrowedV1Authority) Append(ctx context.Context, l evidenceflow.Lease, h restoreevidence.Head, e restoreevidence.Entry) error {
	s, err := a.unwrap(ctx, l)
	if err != nil {
		return err
	}
	return s.owner.Append(ctx, s, h, e)
}
func (a *borrowedV1Authority) ConfirmConsentDrain(ctx context.Context, l evidenceflow.Lease, e restoreevidence.Entry) (bool, error) {
	s, err := a.unwrap(ctx, l)
	if err != nil {
		return false, err
	}
	return s.owner.ConfirmConsentDrain(ctx, s, e)
}

// ConfirmConsentStop verifies the marker through the same held session.
func (a *borrowedV1Authority) ConfirmConsentStop(ctx context.Context, l evidenceflow.Lease, e restoreevidence.Entry) error {
	s, err := a.unwrap(ctx, l)
	if err != nil || s.store.ConfirmConsentStop(ctx, e) != nil || s.Valid(ctx) != nil {
		return evidenceflow.ErrUnconfirmed
	}
	return nil
}
func (s *WithdrawalSession) Valid(ctx context.Context) error {
	if s == nil || s.lease == nil {
		return evidenceflow.ErrUnconfirmed
	}
	return s.lease.Valid(ctx)
}
func (s *WithdrawalSession) Release(ctx context.Context) error {
	if s == nil || s.lease == nil {
		return evidenceflow.ErrUnconfirmed
	}
	return s.lease.Release(ctx)
}
func (s *WithdrawalSession) ConfirmWithdrawal(ctx context.Context, e restoreevidence.WithdrawalV2) error {
	if s.Valid(ctx) != nil {
		return evidenceflow.ErrUnconfirmed
	}
	return s.store.ConfirmWithdrawalV2(ctx, e)
}
func (s *WithdrawalSession) LookupWithdrawal(ctx context.Context, expected restoreevidence.WithdrawalV2, attempt *restoreevidence.WithdrawalV2) (evidenceflow.Lookup, error) {
	if s.Valid(ctx) != nil {
		return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
	}
	absent, found, err := s.store.LookupWithdrawalV2(ctx, expected, attempt)
	if err != nil {
		return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
	}
	if absent {
		return evidenceflow.Absent, nil
	}
	if found {
		return evidenceflow.Found, nil
	}
	return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
}
func (s *WithdrawalSession) HeadWithdrawal(ctx context.Context) (restoreevidence.Head, error) {
	if s.Valid(ctx) != nil {
		return restoreevidence.Head{}, evidenceflow.ErrUnconfirmed
	}
	return s.store.ReadWithdrawalHead(ctx)
}
func (s *WithdrawalSession) AppendWithdrawal(ctx context.Context, head restoreevidence.Head, event restoreevidence.WithdrawalV2) error {
	if s.Valid(ctx) != nil {
		return evidenceflow.ErrUnconfirmed
	}
	return s.store.AppendWithdrawalV2OwnerFenced(ctx, head, event)
}

// Admission methods use the same held lease as the v2 preparation. They do
// not prove external authority or grant permission to release that lease.
func (s *WithdrawalSession) LookupAdmission(ctx context.Context, e restoreevidence.AdmissionV3, attempt *restoreevidence.AdmissionV3, parent restoreevidence.WithdrawalV2) (evidenceflow.Lookup, error) {
	if s.Valid(ctx) != nil {
		return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
	}
	absent, found, err := s.store.LookupAdmissionV3(ctx, e, attempt, parent)
	if err != nil {
		return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
	}
	if absent {
		return evidenceflow.Absent, nil
	}
	if found {
		return evidenceflow.Found, nil
	}
	return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
}
func (s *WithdrawalSession) AppendAdmission(ctx context.Context, h restoreevidence.Head, parent restoreevidence.WithdrawalV2, e restoreevidence.AdmissionV3) error {
	if s.Valid(ctx) != nil {
		return evidenceflow.ErrUnconfirmed
	}
	return s.store.AppendAdmissionV3(ctx, h, parent, e)
}

// ConfirmAdmission verifies an exact candidate under the same held lease.
func (s *WithdrawalSession) ConfirmAdmission(ctx context.Context, e restoreevidence.AdmissionV3, p restoreevidence.WithdrawalV2) error {
	if s.Valid(ctx) != nil {
		return evidenceflow.ErrUnconfirmed
	}
	return s.store.ConfirmAdmissionV3(ctx, e, p)
}

// Completion methods are unconnected and use the same held lease as admission.
func (s *WithdrawalSession) LookupCompletion(ctx context.Context, e restoreevidence.CompletionV4, attempt *restoreevidence.CompletionV4, p restoreevidence.WithdrawalV2, a restoreevidence.AdmissionV3) (evidenceflow.Lookup, error) {
	if s.Valid(ctx) != nil {
		return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
	}
	absent, found, err := s.store.LookupCompletionV4(ctx, e, attempt, p, a)
	if err != nil {
		return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
	}
	if absent {
		return evidenceflow.Absent, nil
	}
	if found {
		return evidenceflow.Found, nil
	}
	return evidenceflow.Unknown, evidenceflow.ErrUnconfirmed
}
func (s *WithdrawalSession) AppendCompletion(ctx context.Context, h restoreevidence.Head, p restoreevidence.WithdrawalV2, a restoreevidence.AdmissionV3, e restoreevidence.CompletionV4) error {
	if s.Valid(ctx) != nil {
		return evidenceflow.ErrUnconfirmed
	}
	return s.store.AppendCompletionV4(ctx, h, p, a, e)
}
