package postgres

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type withdrawalAuthorityFake struct {
	ledger string
	event  *restoreevidence.WithdrawalV2
	parent *restoreevidence.WithdrawalV2
	lost   bool
	writes int
}

func (a *withdrawalAuthorityFake) Valid(context.Context) error { return nil }
func (a *withdrawalAuthorityFake) ConfirmWithdrawal(_ context.Context, e restoreevidence.WithdrawalV2) error {
	if a.parent == nil || *a.parent != e {
		return errors.New("parent mismatch")
	}
	return nil
}
func (a *withdrawalAuthorityFake) LookupWithdrawal(_ context.Context, _ restoreevidence.WithdrawalV2, attempt *restoreevidence.WithdrawalV2) (evidenceflow.Lookup, error) {
	if a.event == nil {
		return evidenceflow.Absent, nil
	}
	if attempt == nil || *a.event != *attempt {
		return evidenceflow.Unknown, errors.New("mismatch")
	}
	return evidenceflow.Found, nil
}
func (a *withdrawalAuthorityFake) HeadWithdrawal(context.Context) (restoreevidence.Head, error) {
	return restoreevidence.Head{LedgerID: a.ledger}, nil
}
func (a *withdrawalAuthorityFake) AppendWithdrawal(_ context.Context, _ restoreevidence.Head, e restoreevidence.WithdrawalV2) error {
	a.writes++
	a.event = &e
	if a.lost {
		return errors.New("lost")
	}
	return nil
}

func TestWithdrawalV2JournalResume(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := identity.WithUser(context.Background(), 701)
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := withdrawalV2Payload{OwnerID: owner, LedgerID: "0123456789abcdef0123456789abcdef", OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Kind: "withdrawal_requested", RequestedAt: "2026-11-24T15:00:00Z"}
	if err = r.prepareWithdrawalV2(ctx, p); err != nil {
		t.Fatal(err)
	}
	a := &withdrawalAuthorityFake{ledger: p.LedgerID, lost: true}
	if err = evidenceflow.ReconcileWithdrawal(ctx, withdrawalV2Journal{r}, a, owner, p.OperationID); err == nil || a.writes != 1 {
		t.Fatal("unknown append accepted")
	}
	r.db.DB.SetMaxIdleConns(0)
	state, err := (withdrawalV2Journal{r}).LoadWithdrawal(ctx, owner, p.OperationID)
	if err != nil || state.Attempt == nil || state.Attempt.Digest != a.event.Digest {
		t.Fatal("durable attempt lost")
	}
	if _, err = (withdrawalV2Journal{r}).LoadWithdrawal(identity.WithUser(ctx, 702), owner, p.OperationID); err == nil {
		t.Fatal("other user read accepted")
	}
	a.lost = false
	if err = evidenceflow.ReconcileWithdrawal(ctx, withdrawalV2Journal{r}, a, owner, p.OperationID); err != nil || a.writes != 1 {
		t.Fatalf("resume: %v writes %d", err, a.writes)
	}
	var stateName string
	if err = r.db.DB.QueryRowContext(ctx, `SELECT state FROM evidence_intents WHERE user_id=701 AND operation_id=$1`, p.OperationID).Scan(&stateName); err != nil || stateName != "prepared" {
		t.Fatalf("unexpected state %s: %v", stateName, err)
	}
}

func TestWithdrawalV2CompletionParentMismatch(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := identity.WithUser(context.Background(), 701)
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ledger := "0123456789abcdef0123456789abcdef"
	request := withdrawalV2Payload{OwnerID: owner, LedgerID: ledger, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "withdrawal_requested", RequestedAt: "2026-11-24T15:00:00Z"}
	if err = r.prepareWithdrawalV2(ctx, request); err != nil {
		t.Fatal(err)
	}
	dbParent := restoreevidence.WithdrawalV2{Version: 2, OwnerID: owner, LedgerID: ledger, OperationID: request.OperationID, Kind: request.Kind, RequestedAt: request.RequestedAt, Generation: 1}
	dbParent.Digest = restoreevidence.WithdrawalV2Digest(dbParent)
	if err = r.bindWithdrawalV2Attempt(ctx, request, dbParent); err != nil {
		t.Fatal(err)
	}
	end := withdrawalV2Payload{OwnerID: owner, LedgerID: ledger, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RequestOperationID: request.OperationID, Kind: "withdrawal_completed", RequestedAt: request.RequestedAt}
	if err = r.prepareWithdrawalV2(ctx, end); err != nil {
		t.Fatal(err)
	}
	externalParent := dbParent
	externalParent.Generation, externalParent.Previous = 2, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	externalParent.Digest = restoreevidence.WithdrawalV2Digest(externalParent)
	a := &withdrawalAuthorityFake{ledger: ledger, parent: &externalParent}
	if err = evidenceflow.ReconcileWithdrawal(ctx, r.WithdrawalJournal(), a, owner, end.OperationID); err == nil || a.writes != 0 {
		t.Fatal("mismatched parent permitted append")
	}
	endEvent := restoreevidence.WithdrawalV2{Version: 2, OwnerID: owner, LedgerID: ledger, OperationID: end.OperationID, RequestOperationID: request.OperationID, Kind: end.Kind, RequestedAt: end.RequestedAt, Generation: 3, Previous: externalParent.Digest}
	endEvent.Digest = restoreevidence.WithdrawalV2Digest(endEvent)
	if err = r.bindWithdrawalV2Attempt(ctx, end, endEvent); err != nil {
		t.Fatal(err)
	}
	a.event = &endEvent
	if err = evidenceflow.ReconcileWithdrawal(ctx, r.WithdrawalJournal(), a, owner, end.OperationID); err == nil || a.writes != 0 {
		t.Fatal("mismatched parent permitted found")
	}
	a.parent = &dbParent
	if err = evidenceflow.ReconcileWithdrawal(ctx, r.WithdrawalJournal(), a, owner, end.OperationID); err != nil {
		t.Fatalf("matching parent: %v", err)
	}
}
