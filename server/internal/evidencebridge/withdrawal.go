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
	return &WithdrawalSession{lease: lease, store: restoreevidence.DynamoStore{Client: lease.Client(), Table: a.table, LedgerID: a.ledger}}, nil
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
