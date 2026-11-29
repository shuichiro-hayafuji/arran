//go:build evidence_test

package postgres

import (
	"context"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceauthority"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidencebridge"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type expiredWriterAuthority struct{ evidenceflow.Authority }
type expiredWriterLease struct{ evidenceflow.Lease }

func (expiredWriterLease) Valid(context.Context) error { return evidenceflow.ErrUnconfirmed }
func (a expiredWriterAuthority) Acquire(ctx context.Context, e restoreevidence.Entry) (evidenceflow.Lease, error) {
	l, err := a.Authority.Acquire(ctx, e)
	if err != nil {
		return nil, err
	}
	return expiredWriterLease{l}, nil
}
func TestEvidenceWriterCandidateIdentityRetryAndLease(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	ctx := identity.WithUser(context.Background(), 701)
	r := openReconciliationRepository(t)
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err = r.prepareEvidenceIntent(ctx, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: op, Kind: "consent_granted", PolicyVersion: "v1"}); err != nil {
		t.Fatal(err)
	}
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{
		"HEAD#" + ledger:                {"pk": &types.AttributeValueMemberS{Value: "HEAD#" + ledger}, "generation": &types.AttributeValueMemberN{Value: "0"}, "digest": &types.AttributeValueMemberS{Value: ""}},
		"STATE#" + ledger + "#" + owner: {"initialized": &types.AttributeValueMemberN{Value: "1"}, "withdrawal": &types.AttributeValueMemberN{Value: "0"}, "pending": &types.AttributeValueMemberN{Value: "0"}, "consent_version": &types.AttributeValueMemberS{Value: ""}},
	}, loseAppend: true}
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: ledger, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	a, err := evidenceauthority.OpenForTest(ctx, db, bridgeIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := evidencebridge.New(a, "evidence", ledger)
	if err != nil {
		t.Fatal(err)
	}
	w := evidenceWriterCandidate{repo: r, v1: bridge}
	if w.reconcile(identity.WithUser(context.Background(), 702), "consent_granted", op) == nil || w.reconcile(ctx, "send_started", op) == nil || w.reconcile(context.Background(), "consent_granted", op) == nil || db.writes != 0 {
		t.Fatal("wrong identity or kind accepted")
	}
	// A different ledger's retained lease must not block this ledger; a
	// same-ledger retained or unknown lease must block before acquisition.
	w.sessions = map[string]evidenceWriterSession{"11111111111111111111111111111111": nil, ledger: nil}
	if w.reconcile(ctx, "consent_granted", op) == nil || db.writes != 0 {
		t.Fatal("same-ledger lease did not block")
	}
	delete(w.sessions, ledger)
	w.v1 = expiredWriterAuthority{bridge}
	if w.reconcile(ctx, "consent_granted", op) == nil || db.writes != 0 {
		t.Fatal("expired lease accepted")
	}
	w.v1 = bridge
	if w.reconcile(ctx, "consent_granted", op) == nil || db.writes != 1 {
		t.Fatal("ambiguous write accepted")
	}
	if err = w.reconcile(ctx, "consent_granted", op); err != nil || db.writes != 1 {
		t.Fatalf("fixed retry: %v writes=%d", err, db.writes)
	}
}

func TestEvidenceWriterCandidateWithdrawalRetry(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	ctx := identity.WithUser(context.Background(), 701)
	r := openReconciliationRepository(t)
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	p := withdrawalV2Payload{OwnerID: owner, LedgerID: ledger, OperationID: op, Kind: "withdrawal_requested", RequestedAt: "2026-11-24T15:00:00Z"}
	if err = r.prepareWithdrawalV2(ctx, p); err != nil {
		t.Fatal(err)
	}
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{"HEAD#" + ledger: {"pk": sv("HEAD#" + ledger), "generation": nv("0"), "digest": sv("")}, "STATE#" + ledger + "#" + owner: {"initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("")}}, loseAppend: true}
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: ledger, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	a, err := evidenceauthority.OpenForTest(ctx, db, bridgeIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := evidencebridge.New(a, "evidence", ledger)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	w := evidenceWriterCandidate{repo: r, acquire: func(_ context.Context, l string) (evidenceWriterSession, error) {
		calls++
		if l != ledger {
			t.Fatal("unexpected ledger")
		}
		return b.AcquireWithdrawal(ctx, l)
	}}
	if w.reconcile(identity.WithUser(context.Background(), 702), "withdrawal_requested", op) == nil || calls != 0 {
		t.Fatal("other owner reached authority")
	}
	if w.reconcile(ctx, "withdrawal_admission", op) == nil || calls != 0 {
		t.Fatal("missing admission reached authority")
	}
	if w.reconcile(ctx, "withdrawal_requested", op) == nil || db.writes != 1 {
		t.Fatal("lost response accepted")
	}
	if err = w.reconcile(ctx, "withdrawal_requested", op); err != nil || db.writes != 1 || calls != 1 {
		t.Fatalf("retry: %v writes=%d acquisitions=%d", err, db.writes, calls)
	}
	db.mu.Lock()
	delete(db.rows, "LEASE#"+ledger)
	db.mu.Unlock()
	if w.reconcile(ctx, "withdrawal_requested", op) == nil || calls != 1 {
		t.Fatal("lost lease triggered another acquisition")
	}
	attempts := 0
	unknown := evidenceWriterCandidate{repo: r, acquire: func(context.Context, string) (evidenceWriterSession, error) {
		attempts++
		return nil, evidenceflow.ErrUnconfirmed
	}}
	if unknown.reconcile(ctx, "withdrawal_requested", op) == nil || unknown.reconcile(ctx, "withdrawal_requested", op) == nil || attempts != 1 {
		t.Fatal("unknown acquisition was retried")
	}
}
