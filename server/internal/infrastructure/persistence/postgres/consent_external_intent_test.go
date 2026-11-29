//go:build evidence_test

package postgres

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceauthority"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidencebridge"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

func TestConsentExternalIntentCandidate(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	base := context.Background()
	a, b := identity.WithUser(base, 701), identity.WithUser(base, 702)
	r := openReconciliationRepository(t)
	if _, err := r.db.Exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if err := r.GrantConsent(a, 701, "v1"); err != nil {
		t.Fatal(err)
	}
	owner, err := r.activeEvidenceOwner(a)
	if err != nil {
		t.Fatal(err)
	}
	ledger := "0123456789abcdef0123456789abcdef"
	ops := []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	if err := r.prepareConsentExternalIntent(b, 701, ledger, ops[0], "v1"); err == nil {
		t.Fatal("other owner prepared intent")
	}
	results := make(chan int, 2)
	start := make(chan struct{})
	for i := range ops {
		go func(i int) {
			<-start
			if r.prepareConsentExternalIntent(a, 701, ledger, ops[i], "v1") == nil {
				results <- i
			} else {
				results <- -1
			}
		}(i)
	}
	close(start)
	first, second := <-results, <-results
	if (first < 0) == (second < 0) {
		t.Fatalf("expected one winner: %d %d", first, second)
	}
	if first < 0 {
		first = second
	}
	op := ops[first]
	otherOp := ops[1-first]
	if err = r.prepareConsentExternalIntent(a, 701, ledger, op, "v1"); err != nil {
		t.Fatal("identical retry", err)
	}
	if r.prepareConsentExternalIntent(a, 701, ledger, otherOp, "v1") == nil || r.prepareConsentExternalIntent(a, 701, "11111111111111111111111111111111", op, "v1") == nil {
		t.Fatal("conflicting retry accepted")
	}
	if r.beginConsentWithdrawalCandidate(a, 701, ledger, otherOp, "v1") == nil {
		t.Fatal("parallel legacy consent candidate accepted")
	}
	if r.prepareConsentExternalIntent(b, 702, ledger, op, "v1") == nil {
		t.Fatal("cross owner operation collision accepted")
	}
	legacyOp := "dddddddddddddddddddddddddddddddd"
	if err = r.beginConsentWithdrawalCandidate(b, 702, ledger, legacyOp, "v1"); err != nil {
		t.Fatal("legacy candidate setup", err)
	}
	if r.prepareConsentExternalIntent(b, 702, ledger, "cccccccccccccccccccccccccccccccc", "v1") == nil {
		t.Fatal("external intent accepted alongside legacy candidate")
	}
	if _, err = r.prepareEvidenceIntent(a, evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: op, Kind: "send_started", PolicyVersion: "v1"}); err == nil {
		t.Fatal("other operation kind reused external intent")
	}
	if _, err = r.db.Exec(`UPDATE consent_external_intents SET requested_policy_version='other' WHERE user_id=701`); err == nil {
		t.Fatal("mutable external intent")
	}
	if _, err = r.db.Exec(`UPDATE evidence_intents SET kind='consent_granted' WHERE user_id=701 AND operation_id=$1`, op); err == nil {
		t.Fatal("mutable linked intent")
	}
	var granted string
	var pending bool
	var count int
	if err = r.db.QueryRow(`SELECT granted_version,withdrawal_pending FROM ai_user_consents WHERE user_id=701`).Scan(&granted, &pending); err != nil || granted != "v1" || pending {
		t.Fatal("preparation changed local consent", err)
	}
	if err = r.db.QueryRow(`SELECT count(*) FROM consent_withdrawal_candidates WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatal("candidate accepted locally", err)
	}
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	key := "STATE#" + ledger + "#" + owner
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{
		"HEAD#" + ledger: {"pk": sv("HEAD#" + ledger), "generation": nv("0"), "digest": sv("")},
		key:              {"pk": sv(key), "initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("v1")},
	}, loseAppend: true}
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
	if _, err = r.db.Exec(`INSERT INTO consent_withdrawal_candidates(user_id,operation_id,owner_id,ledger_id,policy_version,requested_policy_version) SELECT user_id,operation_id,owner_id,ledger_id,policy_version,requested_policy_version FROM consent_external_intents WHERE user_id=701`); err != nil {
		t.Fatal(err)
	}
	if r.prepareConsentExternalIntent(a, 701, ledger, op, "v1") == nil || w.reconcileConsentExternalIntent(a, op) == nil || r.beginConsentWithdrawalCandidate(a, 701, ledger, op, "v1") == nil || w.reconcile(a, "consent_withdrawn", op) == nil || calls != 0 || db.writes != 0 {
		t.Fatal("coexisting legacy candidate reached authority")
	}
	if _, err = r.db.Exec(`ALTER TABLE consent_withdrawal_candidates DISABLE TRIGGER consent_withdrawal_candidates_immutable; DELETE FROM consent_withdrawal_candidates WHERE user_id=701; ALTER TABLE consent_withdrawal_candidates ENABLE TRIGGER consent_withdrawal_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if w.reconcileConsentExternalIntent(b, op) == nil || calls != 0 {
		t.Fatal("other owner reached authority")
	}
	if err = w.reconcileConsentExternalIntent(a, op); !errors.Is(err, errEvidenceIntentUnknown) || db.writes != 1 {
		t.Fatal("unknown response accepted", err)
	}
	if err = w.reconcileConsentExternalIntent(a, op); !errors.Is(err, errConsentExternalNotAccepted) || db.writes != 1 || calls != 1 {
		t.Fatal("fixed retry failed", err)
	}
	markerKey := "REVOKED#" + ledger + "#" + owner
	db.mu.Lock()
	marker := db.rows[markerKey]
	delete(db.rows, markerKey)
	db.mu.Unlock()
	if err = w.reconcileConsentExternalIntent(a, op); !errors.Is(err, errEvidenceIntentUnknown) || db.writes != 1 {
		t.Fatal("missing external stop marker accepted", err)
	}
	db.mu.Lock()
	db.rows[markerKey] = marker
	db.mu.Unlock()
	if err = w.reconcileConsentExternalIntent(a, op); !errors.Is(err, errConsentExternalNotAccepted) || db.writes != 1 || calls != 1 {
		t.Fatal("witness retry failed", err)
	}
	unknownCalls := 0
	unknown := evidenceWriterCandidate{repo: r, acquire: func(context.Context, string) (evidenceWriterSession, error) {
		unknownCalls++
		return nil, errEvidenceIntentUnknown
	}}
	if unknown.reconcileConsentExternalIntent(a, op) == nil || unknown.reconcileConsentExternalIntent(a, op) == nil || unknownCalls != 1 {
		t.Fatal("ambiguous lease acquisition was retried")
	}
	if err = r.db.QueryRow(`SELECT count(*) FROM consent_withdrawal_candidates WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatal("reconcile created local acceptance", err)
	}
	if err = r.db.QueryRow(`SELECT granted_version,withdrawal_pending FROM ai_user_consents WHERE user_id=701`).Scan(&granted, &pending); err != nil || granted != "v1" || pending {
		t.Fatal("reconcile changed local consent", err)
	}
}
