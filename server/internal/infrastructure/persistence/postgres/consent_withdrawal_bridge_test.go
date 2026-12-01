//go:build evidence_test

package postgres

import (
	"context"
	"errors"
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

func TestConsentWithdrawalBridgeCandidate(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	base := context.Background()
	a := identity.WithUser(base, 701)
	b := identity.WithUser(base, 702)
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := r.db.Exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{701, 702} {
		if err := r.GrantConsent(identity.WithUser(base, id), id, "v1"); err != nil {
			t.Fatal(err)
		}
	}
	var owner, other string
	if err := r.db.QueryRow(`SELECT evidence_owner_id FROM users WHERE id=701`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if err := r.db.QueryRow(`SELECT evidence_owner_id FROM users WHERE id=702`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	stateKey := func(o string) string { return "STATE#" + ledger + "#" + o }
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{
		"HEAD#" + ledger: {"pk": sv("HEAD#" + ledger), "generation": nv("0"), "digest": sv("")},
		stateKey(owner):  {"pk": sv(stateKey(owner)), "initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("1"), "consent_version": sv("v1")},
		stateKey(other):  {"pk": sv(stateKey(other)), "initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("v1")},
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
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- r.WithConsent(a, 701, "v1", func(context.Context) error { close(started); <-release; return nil })
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("send did not start")
	}
	if _, err = r.reconcileConsentWithdrawalCandidate(b, 701, ledger, op, "v1", bridge); err == nil || db.writes != 0 {
		t.Fatal("other user reached authority")
	}
	// Unknown head fields must fail before fixing an attempt or writing.
	db.rows["HEAD#"+ledger]["unknown"] = sv("unexpected")
	if _, err = r.reconcileConsentWithdrawalCandidate(a, 701, ledger, op, "v1", bridge); err == nil || db.writes != 0 {
		t.Fatal("unknown head accepted", err)
	}
	var fixed bool
	if err = r.db.QueryRow(`SELECT attempt_generation IS NOT NULL FROM evidence_intents WHERE user_id=701 AND operation_id=$1`, op).Scan(&fixed); err != nil || fixed {
		t.Fatal("attempt fixed from unknown head", err)
	}
	delete(db.rows["HEAD#"+ledger], "unknown")
	db.loseAppend = true
	if _, err = r.reconcileConsentWithdrawalCandidate(a, 701, ledger, op, "v1", bridge); err == nil || db.writes != 1 {
		t.Fatal("lost append response accepted", err)
	}
	db.failState = true
	if _, err = r.reconcileConsentWithdrawalCandidate(a, 701, ledger, op, "v1", bridge); err == nil || db.writes != 1 {
		t.Fatal("unknown external drain accepted", err)
	}
	db.failState = false
	db.dropLeaseAfterState = true
	if _, err = r.reconcileConsentWithdrawalCandidate(a, 701, ledger, op, "v1", bridge); err == nil || db.writes != 1 {
		t.Fatal("lease loss during drain accepted", err)
	}
	db.dropLeaseAfterState = false
	var n int
	if err = r.db.QueryRow(`SELECT count(*) FROM consent_withdrawal_drains WHERE user_id=701`).Scan(&n); err != nil || n != 0 {
		t.Fatal("unknown drain persisted", err)
	}
	if _, err = r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old binary bypassed unknown drain")
	}
	result, err := r.reconcileConsentWithdrawalCandidate(a, 701, ledger, op, "v1", bridge)
	if err != nil || !result.Witnessed || !result.DrainPending || db.writes != 1 {
		t.Fatal("external inflight was not held", result, err)
	}
	// The witness exists but its drain is unresolved. A new operation must
	// not trap the owner behind two incompatible pending candidates.
	if _, err = r.reconcileConsentWithdrawalCandidate(a, 701, ledger, "dddddddddddddddddddddddddddddddd", "v1", bridge); err == nil || db.writes != 1 {
		t.Fatal("new operation accepted before prior drain", err)
	}
	if err = r.db.QueryRow(`SELECT count(*) FROM consent_withdrawal_candidates WHERE user_id=701`).Scan(&n); err != nil || n != 1 {
		t.Fatal("second candidate persisted", err)
	}
	close(release)
	if err = <-finished; err != nil {
		t.Fatal(err)
	}
	result, err = r.reconcileConsentWithdrawalCandidate(a, 701, ledger, op, "v1", bridge)
	if err != nil || !result.DrainPending {
		t.Fatal("external inflight ignored after local drain", result, err)
	}
	// The fake external sender independently reports its completion.
	db.rows[stateKey(owner)]["pending"] = nv("0")
	result, err = r.reconcileConsentWithdrawalCandidate(a, 701, ledger, op, "v1", bridge)
	if err != nil || !result.Witnessed || !result.DrainPending || db.writes != 1 {
		t.Fatal("external zero must remain pending", result, err)
	}
	var pending bool
	if err = r.db.QueryRow(`SELECT withdrawal_pending FROM ai_user_consents WHERE user_id=701`).Scan(&pending); err != nil || !pending {
		t.Fatal("pending cleared without atomic boundary", err)
	}
	if err = r.db.QueryRow(`SELECT count(*) FROM consent_withdrawal_drains WHERE user_id=701`).Scan(&n); err != nil || n != 0 {
		t.Fatal("untrusted drain was persisted", err)
	}
	if _, err = r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old binary cleared pending")
	}
	// Even a stray local receipt cannot authorize old SQL.
	var ownerID, digest string
	var gen int64
	if err = r.db.QueryRow(`SELECT owner_id,event_generation,event_digest FROM evidence_intents WHERE user_id=701 AND operation_id=$1`, op).Scan(&ownerID, &gen, &digest); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.Exec(`INSERT INTO consent_withdrawal_drains(user_id,operation_id,owner_id,ledger_id,event_generation,event_digest) VALUES(701,$1,$2,$3,$4,$5)`, op, ownerID, ledger, gen, digest); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("stray receipt released old SQL")
	}
	if done, err := r.finishConsentWithdrawal(a, 701); err != nil || done {
		t.Fatal("stray receipt released current path", err)
	}
	result, err = r.reconcileConsentWithdrawalCandidate(a, 701, ledger, op, "v1", bridge)
	if err != nil || !result.DrainPending {
		t.Fatal("retry released untrusted receipt", err)
	}
	// A newer policy can coexist with a restored older grant and account prep.
	if _, err = r.db.Exec(`UPDATE ai_consent_policy SET version='v2',description='policy2' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.Exec(`UPDATE ai_user_consents SET granted_version='v1' WHERE user_id=702`); err != nil {
		t.Fatal(err)
	}
	if err = r.RefreshWithdrawalBatchHealth(base); err != nil {
		t.Fatal(err)
	}
	prep, err := r.prepareWithdrawalV2Admission(b, 702, ledger, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	session, err := bridge.AcquireWithdrawal(base, ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err = evidenceflow.ReconcileWithdrawal(b, r.WithdrawalJournal(), session, other, prep.OperationID); err != nil {
		t.Fatal("write preparation", err)
	}
	if err = session.Release(base); err != nil {
		t.Fatal(err)
	}
	second := "cccccccccccccccccccccccccccccccc"
	result, err = r.reconcileConsentWithdrawalCandidate(b, 702, ledger, second, "v2", bridge)
	if err != nil || !result.Witnessed || !result.DrainPending {
		t.Fatal("consent after account preparation", result, err)
	}
	var stored string
	if err = r.db.QueryRow(`SELECT policy_version FROM consent_withdrawal_candidates WHERE user_id=702 AND operation_id=$1`, second).Scan(&stored); err != nil || stored != "v1" {
		t.Fatal("old grant version lost", err)
	}
	if _, err = r.reconcileConsentWithdrawalCandidate(b, 702, ledger, second, "v1", bridge); !errors.Is(err, errEvidenceIntentUnknown) {
		t.Fatal("changed requested version accepted", err)
	}
}

func TestConsentWithdrawalBridgeRestoreCandidate(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationSchema(t, Migrate)
	base := context.Background()
	ctx := identity.WithUser(base, 701)
	if _, err := r.db.Exec(`INSERT INTO users(id,username,password_hash) VALUES(701,'fixture','fixture')`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if err := r.GrantConsent(ctx, 701, "v1"); err != nil {
		t.Fatal(err)
	}
	var owner string
	if err := r.db.QueryRow(`SELECT evidence_owner_id FROM users WHERE id=701`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	key := "STATE#" + ledger + "#" + owner
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{"HEAD#" + ledger: {"pk": sv("HEAD#" + ledger), "generation": nv("0"), "digest": sv("")}, key: {"pk": sv(key), "initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("v1")}}}
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: ledger, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	authority, err := evidenceauthority.OpenForTest(base, db, bridgeIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := evidencebridge.New(authority, "evidence", ledger)
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.reconcileConsentWithdrawalCandidate(ctx, 701, ledger, op, "v1", bridge)
	if err != nil || !result.Witnessed || !result.DrainPending {
		t.Fatal("candidate reconcile", result, err)
	}
	var count int
	if err = r.db.QueryRow(`SELECT count(*) FROM consent_withdrawal_drains`).Scan(&count); err != nil || count != 0 {
		t.Fatal("unexpected local drain", err)
	}
	in, err := (evidenceJournal{repo: r}).Load(ctx, owner, op)
	if err != nil || in.Attempt == nil {
		t.Fatal("missing witness", err)
	}
	candidate := restoreCandidateInput{RunID: "33333333333333333333333333333333", CandidateID: "44444444444444444444444444444444", Head: restoreevidence.Head{LedgerID: ledger, Generation: in.Attempt.Generation, Digest: in.Attempt.Digest}, Records: []restoreevidence.MixedRecord{{Version: 1, V1: in.Attempt}}}
	if err = r.reapplyRestoreCandidate(base, candidate); err != nil {
		t.Fatal("restore of normal pending candidate", err)
	}
	var pending bool
	var revoked bool
	if err = r.db.QueryRow(`SELECT withdrawal_pending,granted_version IS NULL FROM ai_user_consents WHERE user_id=701`).Scan(&pending, &revoked); err != nil || !pending || !revoked {
		t.Fatal("restore did not retain hold", err)
	}
}
