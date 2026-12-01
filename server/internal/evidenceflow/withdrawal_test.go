package evidenceflow

import (
	"context"
	"errors"
	"testing"

	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type withdrawalFixture struct {
	intent                        WithdrawalIntent
	head                          restoreevidence.Head
	event                         *restoreevidence.WithdrawalV2
	bindLost, appendLost, invalid bool
	writes                        int
}

func (f *withdrawalFixture) LoadWithdrawal(context.Context, string, string) (WithdrawalIntent, error) {
	return f.intent, nil
}
func (f *withdrawalFixture) BindWithdrawal(_ context.Context, _ WithdrawalIntent, e restoreevidence.WithdrawalV2) error {
	f.intent.Attempt = &e
	if f.bindLost {
		return errors.New("lost DB reply")
	}
	return nil
}
func (f *withdrawalFixture) Valid(context.Context) error {
	if f.invalid {
		return errors.New("invalid lease")
	}
	return nil
}
func (f *withdrawalFixture) ConfirmWithdrawal(context.Context, restoreevidence.WithdrawalV2) error {
	return nil
}
func (f *withdrawalFixture) LookupWithdrawal(_ context.Context, _ restoreevidence.WithdrawalV2, attempt *restoreevidence.WithdrawalV2) (Lookup, error) {
	if f.event == nil {
		return Absent, nil
	}
	if attempt == nil || *attempt != *f.event {
		return Unknown, errors.New("mismatch")
	}
	return Found, nil
}
func (f *withdrawalFixture) HeadWithdrawal(context.Context) (restoreevidence.Head, error) {
	return f.head, nil
}
func (f *withdrawalFixture) AppendWithdrawal(_ context.Context, _ restoreevidence.Head, e restoreevidence.WithdrawalV2) error {
	f.writes++
	f.event = &e
	if f.appendLost {
		return errors.New("lost external reply")
	}
	return nil
}
func TestWithdrawalReconcileDurableAttempts(t *testing.T) {
	ctx := context.Background()
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "11111111111111111111111111111111"
	op := "22222222222222222222222222222222"
	newFixture := func() *withdrawalFixture {
		return &withdrawalFixture{intent: WithdrawalIntent{Expected: restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: owner, OperationID: op, Kind: "withdrawal_requested", RequestedAt: "2026-11-29T00:00:00Z"}}, head: restoreevidence.Head{LedgerID: ledger}}
	}
	t.Run("lost external reply resumes exact record", func(t *testing.T) {
		f := newFixture()
		f.appendLost = true
		if !errors.Is(ReconcileWithdrawal(ctx, f, f, owner, op), ErrUnconfirmed) || f.writes != 1 {
			t.Fatal("lost reply accepted")
		}
		f.appendLost = false
		if err := ReconcileWithdrawal(ctx, f, f, owner, op); err != nil || f.writes != 1 {
			t.Fatalf("resume: %v %d", err, f.writes)
		}
	})
	t.Run("lost bind reply never writes then head conflict holds", func(t *testing.T) {
		f := newFixture()
		f.bindLost = true
		if !errors.Is(ReconcileWithdrawal(ctx, f, f, owner, op), ErrUnconfirmed) || f.writes != 0 {
			t.Fatal("uncertain bind wrote")
		}
		f.bindLost = false
		f.head.Generation = 1
		f.head.Digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		if !errors.Is(ReconcileWithdrawal(ctx, f, f, owner, op), ErrManualHold) || f.writes != 0 {
			t.Fatal("head conflict not held")
		}
	})
	t.Run("found without attempt or bad lease rejected", func(t *testing.T) {
		f := newFixture()
		f.event = &restoreevidence.WithdrawalV2{}
		if ReconcileWithdrawal(ctx, f, f, owner, op) == nil {
			t.Fatal("found without attempt")
		}
		f.event = nil
		f.invalid = true
		if ReconcileWithdrawal(ctx, f, f, owner, op) == nil || f.writes != 0 {
			t.Fatal("invalid lease")
		}
	})
}
