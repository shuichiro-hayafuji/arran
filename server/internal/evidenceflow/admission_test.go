package evidenceflow

import (
	"context"
	"errors"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
	"testing"
)

type admissionJournalFake struct{ in AdmissionIntent }

func (j admissionJournalFake) LoadAdmission(context.Context, string, string) (AdmissionIntent, error) {
	return j.in, nil
}
func (j admissionJournalFake) BindAdmission(context.Context, AdmissionIntent, restoreevidence.AdmissionV3) error {
	return errors.New("unexpected bind")
}

type raceAdmission struct {
	head           restoreevidence.Head
	states         []Lookup
	reads, appends int
}

func (a *raceAdmission) Valid(context.Context) error { return nil }
func (a *raceAdmission) ConfirmWithdrawal(context.Context, restoreevidence.WithdrawalV2) error {
	return nil
}
func (a *raceAdmission) LookupAdmission(context.Context, restoreevidence.AdmissionV3, *restoreevidence.AdmissionV3, restoreevidence.WithdrawalV2) (Lookup, error) {
	v := a.states[a.reads]
	a.reads++
	return v, nil
}
func (a *raceAdmission) HeadWithdrawal(context.Context) (restoreevidence.Head, error) {
	return a.head, nil
}
func (a *raceAdmission) AppendAdmission(context.Context, restoreevidence.Head, restoreevidence.WithdrawalV2, restoreevidence.AdmissionV3) error {
	a.appends++
	return nil
}
func TestAdmissionConcurrentHeadAdvanceRechecksFixedAttempt(t *testing.T) {
	ledger, owner, op, confirm := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	p := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: owner, OperationID: op, Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z", Generation: 1}
	p.Digest = restoreevidence.WithdrawalV2Digest(p)
	expected := restoreevidence.AdmissionV3{Version: 3, LedgerID: ledger, OwnerID: owner, OperationID: confirm, PreparationOperationID: op, PreparationGeneration: 1, PreparationDigest: p.Digest, LogicalAt: "2026-11-29T01:02:04Z"}
	attempt := expected
	attempt.Generation = 2
	attempt.Previous = p.Digest
	attempt.Digest = restoreevidence.AdmissionV3Digest(attempt)
	for _, tc := range []struct {
		name   string
		second Lookup
		want   error
	}{{"found", Found, nil}, {"absent", Absent, ErrManualHold}, {"unknown", Unknown, ErrUnconfirmed}} {
		t.Run(tc.name, func(t *testing.T) {
			a := &raceAdmission{head: restoreevidence.Head{LedgerID: ledger, Generation: 2, Digest: attempt.Digest}, states: []Lookup{Absent, tc.second}}
			err := ReconcileAdmission(context.Background(), admissionJournalFake{AdmissionIntent{Expected: expected, Attempt: &attempt, Parent: p}}, a, owner, op)
			if !errors.Is(err, tc.want) || a.reads != 2 || a.appends != 0 {
				t.Fatalf("got %v reads=%d appends=%d", err, a.reads, a.appends)
			}
		})
	}
}
