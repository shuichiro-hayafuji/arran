//go:build evidence_test

package postgres

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceauthority"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidencebridge"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type pausedAppendAuthority struct {
	evidenceflow.Authority
	entered, release chan struct{}
}

func (a pausedAppendAuthority) Append(context.Context, evidenceflow.Lease, restoreevidence.Head, restoreevidence.Entry) error {
	close(a.entered)
	<-a.release
	return nil
}

// This intentionally demonstrates the unresolved cross-system race. It is not
// a safety guarantee; runtime intake must remain disabled until it is fixed.
func TestEvidenceWriterCandidateGuardRaceUnresolved(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	ctx := identity.WithUser(context.Background(), 701)
	r := openReconciliationRepository(t)
	if _, err := r.db.Exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if err := r.GrantConsent(ctx, 701, "v1"); err != nil {
		t.Fatal(err)
	}
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ledger := "0123456789abcdef0123456789abcdef"
	paused := pausedAppendAuthority{entered: make(chan struct{}), release: make(chan struct{})}
	g := pendingV1Guard{Authority: paused, repo: r, user: 701}
	result := make(chan error, 1)
	go func() {
		result <- g.Append(ctx, nil, restoreevidence.Head{}, restoreevidence.Entry{OwnerID: owner, LedgerID: ledger, Kind: "send_started"})
	}()
	select {
	case <-paused.entered: // DB check has passed; external operation has not returned.
	case err := <-result:
		t.Fatalf("external operation was not reached: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for external operation")
	}
	err = r.beginConsentWithdrawalCandidate(ctx, 701, ledger, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "v1")
	close(paused.release)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-result; err != nil {
		t.Fatalf("race reproducer did not reach external success: %v", err)
	}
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
	calls := 0
	w := evidenceWriterCandidate{repo: r, acquire: func(ctx context.Context, ledger string) (evidenceWriterSession, error) {
		calls++
		return bridge.AcquireWithdrawal(ctx, ledger)
	}}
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
	if w.reconcile(ctx, "consent_granted", op) == nil || db.writes != 1 {
		t.Fatal("ambiguous write accepted")
	}
	if err = w.reconcile(ctx, "consent_granted", op); err != nil || db.writes != 1 || calls != 1 {
		t.Fatalf("fixed retry: %v writes=%d", err, db.writes)
	}
	db.mu.Lock()
	delete(db.rows, "LEASE#"+ledger)
	db.mu.Unlock()
	if w.reconcile(ctx, "consent_granted", op) == nil || calls != 1 {
		t.Fatal("lost lease accepted or reacquired")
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

func TestEvidenceWriterCandidateSharedConsentLease(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	for _, first := range []string{"consent_withdrawn", "withdrawal_requested"} {
		t.Run(first, func(t *testing.T) {
			ctx := identity.WithUser(context.Background(), 701)
			r := openReconciliationRepository(t)
			if _, err := r.db.Exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
				t.Fatal(err)
			}
			if err := r.GrantConsent(ctx, 701, "v1"); err != nil {
				t.Fatal(err)
			}
			owner, err := r.activeEvidenceOwner(ctx)
			if err != nil {
				t.Fatal(err)
			}
			ledger, consent, withdrawal := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			if err = r.prepareWithdrawalV2(ctx, withdrawalV2Payload{OwnerID: owner, LedgerID: ledger, OperationID: withdrawal, Kind: "withdrawal_requested", RequestedAt: "2026-11-24T15:00:00Z"}); err != nil {
				t.Fatal(err)
			}
			if err = r.beginConsentWithdrawalCandidate(ctx, 701, ledger, consent, "v1"); err != nil {
				t.Fatal(err)
			}
			sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
			nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
			state := "STATE#" + ledger + "#" + owner
			db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{
				"HEAD#" + ledger: {"pk": sv("HEAD#" + ledger), "generation": nv("0"), "digest": sv("")},
				state:            {"pk": sv(state), "initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("v1")},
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
			calls := 0
			w := evidenceWriterCandidate{repo: r, acquire: func(ctx context.Context, l string) (evidenceWriterSession, error) {
				calls++
				return bridge.AcquireWithdrawal(ctx, l)
			}}
			firstOp, second, secondOp := consent, "withdrawal_requested", withdrawal
			if first == "withdrawal_requested" {
				firstOp, second, secondOp = withdrawal, "consent_withdrawn", consent
			}
			if err = w.reconcile(ctx, first, firstOp); err == nil {
				t.Fatal("unknown first append accepted")
			}
			if err = w.reconcile(ctx, first, firstOp); err != nil {
				t.Fatal("retry first:", err)
			}
			db.loseAppend = true
			if err = w.reconcile(ctx, second, secondOp); err == nil {
				t.Fatal("unknown second append accepted")
			}
			if err = w.reconcile(ctx, second, secondOp); err != nil {
				t.Fatal("same lease second:", err)
			}
			if calls != 1 || db.writes != 2 {
				t.Fatalf("calls=%d writes=%d", calls, db.writes)
			}
			var pending bool
			if err = r.db.QueryRow(`SELECT withdrawal_pending FROM ai_user_consents WHERE user_id=701`).Scan(&pending); err != nil || !pending {
				t.Fatal("drain must stay pending", err)
			}
			db.mu.Lock()
			delete(db.rows, "LEASE#"+ledger)
			db.mu.Unlock()
			if w.reconcile(ctx, "consent_withdrawn", consent) == nil || calls != 1 {
				t.Fatal("lost lease accepted or reacquired")
			}
			attempts := 0
			unknown := evidenceWriterCandidate{repo: r, acquire: func(context.Context, string) (evidenceWriterSession, error) {
				attempts++
				return nil, evidenceflow.ErrUnconfirmed
			}}
			if unknown.reconcile(ctx, "consent_withdrawn", consent) == nil || unknown.reconcile(ctx, "consent_withdrawn", consent) == nil || attempts != 1 {
				t.Fatal("unknown consent lease acquisition was retried")
			}
		})
	}
}

func TestEvidenceWriterCandidateSendDrainAndOtherOwner(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	base := context.Background()
	a, b := identity.WithUser(base, 701), identity.WithUser(base, 702)
	r := openReconciliationRepository(t)
	if _, err := r.db.Exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		ctx  context.Context
		user int64
	}{{a, 701}, {b, 702}} {
		if err := r.GrantConsent(x.ctx, x.user, "v1"); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := r.activeEvidenceOwner(a)
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.activeEvidenceOwner(b)
	if err != nil {
		t.Fatal(err)
	}
	ledger, start, revoke, finish, otherOp := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc", "dddddddddddddddddddddddddddddddd"
	blockedStart := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	oldGrant, blockedGrant := "11111111111111111111111111111111", "22222222222222222222222222222222"
	pendingStart, pendingGrant := "33333333333333333333333333333333", "44444444444444444444444444444444"
	for _, v := range []struct {
		ctx    context.Context
		intent evidenceIntent
	}{
		{a, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: start, Kind: "send_started", PolicyVersion: "v1"}},
		{a, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: blockedStart, Kind: "send_started", PolicyVersion: "v1"}},
		{a, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: oldGrant, Kind: "consent_granted", PolicyVersion: "v1"}},
		{a, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: blockedGrant, Kind: "consent_granted", PolicyVersion: "v1"}},
		{a, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: pendingStart, Kind: "send_started", PolicyVersion: "v1"}},
		{a, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: pendingGrant, Kind: "consent_granted", PolicyVersion: "v1"}},
		{b, evidenceIntent{OwnerID: other, LedgerID: ledger, OperationID: otherOp, Kind: "consent_granted", PolicyVersion: "v1"}},
	} {
		if _, err = r.prepareEvidenceIntent(v.ctx, v.intent); err != nil {
			t.Fatal(err)
		}
	}
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	state := func(o string) string { return "STATE#" + ledger + "#" + o }
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{
		"HEAD#" + ledger: {"pk": sv("HEAD#" + ledger), "generation": nv("0"), "digest": sv("")},
		state(owner):     {"pk": sv(state(owner)), "initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("v1")},
		state(other):     {"pk": sv(state(other)), "initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("v1")},
	}}
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: ledger, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	auth, err := evidenceauthority.OpenForTest(base, db, bridgeIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := evidencebridge.New(auth, "evidence", ledger)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	w := evidenceWriterCandidate{repo: r, acquire: func(ctx context.Context, l string) (evidenceWriterSession, error) {
		calls++
		return bridge.AcquireWithdrawal(ctx, l)
	}}
	db.loseAppend = true
	if err = w.reconcile(a, "consent_granted", oldGrant); err == nil {
		t.Fatal("lost grant response accepted")
	}
	if err = w.reconcile(a, "send_started", start); err != nil {
		t.Fatal("start", err)
	}
	if _, err = r.prepareEvidenceIntent(a, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: finish, RelatedOperationID: start, Kind: "send_completed", PolicyVersion: "v1"}); err != nil {
		t.Fatal(err)
	}
	if err = r.beginConsentWithdrawalCandidate(a, 701, ledger, revoke, "v1"); err != nil {
		t.Fatal(err)
	}
	if w.reconcile(a, "send_started", pendingStart) == nil || w.reconcile(a, "consent_granted", pendingGrant) == nil || db.writes != 2 {
		t.Fatal("pending withdrawal allowed new external append")
	}
	if err = w.reconcile(a, "consent_granted", oldGrant); err != nil || db.writes != 2 {
		t.Fatal("pending withdrawal blocked readback of committed grant", err)
	}
	if err = w.reconcile(a, "consent_withdrawn", revoke); err != nil {
		t.Fatal("revoke", err)
	}
	if w.reconcile(a, "send_started", blockedStart) == nil || w.reconcile(a, "consent_granted", blockedGrant) == nil || db.writes != 3 {
		t.Fatal("send after consent withdrawal was accepted")
	}
	if err = w.reconcile(a, "consent_granted", oldGrant); err != nil || db.writes != 3 {
		t.Fatal("prior witnessed grant did not permit readback", err)
	}
	if err = w.reconcile(b, "consent_granted", otherOp); err != nil {
		t.Fatal("other owner", err)
	}
	if err = w.reconcile(a, "send_completed", finish); err != nil {
		t.Fatal("finish", err)
	}
	if calls != 1 || db.writes != 5 || db.rows[state(owner)]["pending"].(*types.AttributeValueMemberN).Value != "0" {
		t.Fatalf("calls=%d writes=%d pending=%v", calls, db.writes, db.rows[state(owner)]["pending"])
	}
	var pending bool
	if err = r.db.QueryRow(`SELECT withdrawal_pending FROM ai_user_consents WHERE user_id=701`).Scan(&pending); err != nil || !pending {
		t.Fatal("local drain must remain pending", err)
	}
	db.mu.Lock()
	delete(db.rows, "LEASE#"+ledger)
	db.mu.Unlock()
	if w.reconcile(b, "consent_granted", otherOp) == nil || calls != 1 {
		t.Fatal("lost lease accepted or reacquired")
	}
	attempts := 0
	unknown := evidenceWriterCandidate{repo: r, acquire: func(context.Context, string) (evidenceWriterSession, error) {
		attempts++
		return nil, evidenceflow.ErrUnconfirmed
	}}
	if unknown.reconcile(b, "consent_granted", otherOp) == nil || unknown.reconcile(b, "consent_granted", otherOp) == nil || attempts != 1 {
		t.Fatal("unknown acquisition was retried")
	}
}
