package postgres

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

func TestConsentWithdrawalCandidate(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	base := context.Background()
	a := identity.WithUser(base, 701)
	b := identity.WithUser(base, 702)
	third := identity.WithUser(base, 711)
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := r.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`)
	for _, id := range []int64{701, 702, 711} {
		if err := r.GrantConsent(identity.WithUser(base, id), id, "v1"); err != nil {
			t.Fatal(err)
		}
	}
	// Suppressing the immutable candidate must roll back both the intent and revocation.
	exec(`CREATE FUNCTION suppress_consent_candidate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`)
	exec(`CREATE TRIGGER suppress_consent_candidate BEFORE INSERT ON consent_withdrawal_candidates FOR EACH ROW EXECUTE FUNCTION suppress_consent_candidate()`)
	if r.beginConsentWithdrawalCandidate(third, 711, ledger, "cccccccccccccccccccccccccccccccc", "v1") == nil {
		t.Fatal("suppressed candidate accepted")
	}
	var grant string
	var count int
	if err := r.db.QueryRow(`SELECT granted_version,(SELECT count(*) FROM evidence_intents WHERE user_id=711) FROM ai_user_consents WHERE user_id=711`).Scan(&grant, &count); err != nil || grant != "v1" || count != 0 {
		t.Fatal("partial rollback", err)
	}
	exec(`DROP TRIGGER suppress_consent_candidate ON consent_withdrawal_candidates`)
	exec(`DROP FUNCTION suppress_consent_candidate()`)
	// In-flight send is allowed to drain, but later sends and grants are blocked.
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- r.WithConsent(a, 701, "v1", func(context.Context) error { close(started); <-release; return nil })
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("send did not start")
	}
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- r.beginConsentWithdrawalCandidate(a, 701, ledger, op, "v1") }()
	}
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal("same operation retry", err)
		}
	}
	if err := r.beginConsentWithdrawalCandidate(a, 702, ledger, "ffffffffffffffffffffffffffffffff", "v1"); err == nil {
		t.Fatal("cross-user context accepted")
	}
	if err := r.beginConsentWithdrawalCandidate(b, 702, ledger, op, "v1"); err == nil {
		t.Fatal("other owner reused operation")
	}
	if err := r.beginConsentWithdrawalCandidate(a, 701, ledger, "dddddddddddddddddddddddddddddddd", "v1"); err == nil {
		t.Fatal("different pending operation accepted")
	}
	if err := r.beginConsentWithdrawalCandidate(a, 701, "ffffffffffffffffffffffffffffffff", op, "v1"); err == nil {
		t.Fatal("changed ledger accepted")
	}
	if err := r.WithConsent(a, 701, "v1", func(context.Context) error { t.Error("revoked send started"); return nil }); !errors.Is(err, identity.ErrConsentRequired) {
		t.Fatal("new send not blocked", err)
	}
	if err := r.GrantConsent(a, 701, "v1"); !errors.Is(err, identity.ErrConsentRequired) {
		t.Fatal("grant not blocked", err)
	}
	if done, err := r.finishConsentWithdrawal(a, 701); err != nil || done {
		t.Fatal("inflight not held", err)
	}
	// The previous binary does not consult candidates; DB guards must stop it.
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old finish cleared pending")
	}
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE,granted_version='v1' WHERE user_id=701`); err == nil {
		t.Fatal("old binary regrant accepted")
	}
	if _, err := r.db.Exec(`DELETE FROM ai_user_consents WHERE user_id=701`); err == nil {
		t.Fatal("old binary deleted pending consent")
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if done, err := r.finishConsentWithdrawal(a, 701); err != nil || done {
		t.Fatal("unwitnessed candidate released", err)
	}
	// The old process may finish after all inflight markers disappear.
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old finish after drain cleared pending")
	}
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET granted_version='v1',withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old grant after drain accepted")
	}
	called := false
	if err := r.WithConsent(a, 701, "v1", func(context.Context) error { called = true; return nil }); !errors.Is(err, identity.ErrConsentRequired) || called {
		t.Fatal("callback ran after old finish", err)
	}
	// Simulate losing the response after the database commit has succeeded.
	loseResponse := func() error {
		if err := r.beginConsentWithdrawalCandidate(a, 701, ledger, op, "v1"); err != nil {
			return err
		}
		return errors.New("response lost after commit")
	}
	if err := loseResponse(); err == nil {
		t.Fatal("response loss not simulated")
	}
	// A lost response cannot change the payload or create a second candidate.
	if err := r.beginConsentWithdrawalCandidate(a, 701, ledger, op, "v1"); err != nil {
		t.Fatal("lost response retry", err)
	}
	if err := r.db.QueryRow(`SELECT count(*) FROM consent_withdrawal_candidates WHERE user_id=701`).Scan(&count); err != nil || count != 1 {
		t.Fatal("duplicate candidate", err)
	}
	if _, err := r.db.Exec(`UPDATE evidence_intents SET policy_version='other' WHERE user_id=701 AND operation_id=$1`, op); err == nil {
		t.Fatal("intent payload mutable")
	}
	if _, err := r.db.Exec(`DELETE FROM consent_withdrawal_candidates WHERE user_id=701`); err == nil {
		t.Fatal("candidate mutable")
	}
	// Simulate a partial restore that removed or revived the consent row.
	exec(`ALTER TABLE ai_user_consents DISABLE TRIGGER protect_unwitnessed_consent_withdrawal`)
	exec(`DELETE FROM ai_user_consents WHERE user_id=701`)
	exec(`ALTER TABLE ai_user_consents ENABLE TRIGGER protect_unwitnessed_consent_withdrawal`)
	if r.beginConsentWithdrawalCandidate(a, 701, ledger, op, "v1") == nil {
		t.Fatal("missing pending consent accepted")
	}
	called = false
	if err := r.WithConsent(a, 701, "v1", func(context.Context) error { called = true; return nil }); err == nil || called {
		t.Fatal("send after missing consent")
	}
	exec(`INSERT INTO ai_user_consents(user_id,granted_version,withdrawal_pending) VALUES(701,NULL,TRUE)`)
	exec(`ALTER TABLE ai_user_consents DISABLE TRIGGER protect_unwitnessed_consent_withdrawal`)
	exec(`UPDATE ai_user_consents SET granted_version='v1',withdrawal_pending=FALSE WHERE user_id=701`)
	exec(`ALTER TABLE ai_user_consents ENABLE TRIGGER protect_unwitnessed_consent_withdrawal`)
	if r.beginConsentWithdrawalCandidate(a, 701, ledger, op, "v1") == nil {
		t.Fatal("revived grant accepted")
	}
	called = false
	if err := r.WithConsent(a, 701, "v1", func(context.Context) error { called = true; return nil }); err == nil || called {
		t.Fatal("old send after revived grant")
	}
	exec(`UPDATE ai_user_consents SET granted_version=NULL,withdrawal_pending=TRUE WHERE user_id=701`)
	// Synthetic local witness: identical fake digest columns do not prove the
	// event, and a suppressed pending update must never report completion.
	var owner string
	if err := r.db.QueryRow(`SELECT evidence_owner_id FROM users WHERE id=701`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	fakeDigest := strings.Repeat("f", 64)
	exec(`UPDATE evidence_intents SET state='witnessed',attempt_generation=1,attempt_previous='',attempt_digest=$1,event_generation=1,event_digest=$1 WHERE user_id=701 AND operation_id=$2`, fakeDigest, op)
	if done, err := r.finishConsentWithdrawal(a, 701); err == nil || done {
		t.Fatal("forged witness accepted")
	}
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old finish accepted forged digest")
	}
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET granted_version='v1',withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old grant accepted forged digest")
	}
	called = false
	if err := r.WithConsent(a, 701, "v1", func(context.Context) error { called = true; return nil }); err == nil || called {
		t.Fatal("send after forged witness")
	}
	if err := r.beginConsentWithdrawalCandidate(a, 701, ledger, op, "v1"); err == nil {
		t.Fatal("historical retry accepted forged witness")
	}
	e := restoreevidence.Entry{LedgerID: ledger, OwnerID: owner, OperationID: op, Kind: "consent_withdrawn", PolicyVersion: "v1", Generation: 1}
	e.Digest = restoreevidence.Digest(e)
	exec(`UPDATE evidence_intents SET attempt_digest=$1,event_digest=$1 WHERE user_id=701 AND operation_id=$2`, e.Digest, op)
	var sqlDigest string
	if err := r.db.QueryRow(`SELECT consent_candidate_event_digest($1,$2,$3,$4,$5,$6)`, ledger, owner, op, "v1", "", int64(1)).Scan(&sqlDigest); err != nil || sqlDigest != e.Digest {
		t.Fatal("SQL and Go digest differ", err)
	}
	unicode := e
	unicode.PolicyVersion = "日本語"
	unicode.Generation = 2
	unicode.Previous = strings.Repeat("a", 64)
	unicode.Digest = restoreevidence.Digest(unicode)
	if err := r.db.QueryRow(`SELECT consent_candidate_event_digest($1,$2,$3,$4,$5,$6)`, ledger, owner, op, unicode.PolicyVersion, unicode.Previous, int64(2)).Scan(&sqlDigest); err != nil || sqlDigest != unicode.Digest {
		t.Fatal("UTF-8 digest differs", err)
	}
	exec(`ALTER TABLE evidence_operation_namespace DISABLE TRIGGER evidence_operation_namespace_immutable`)
	exec(`DELETE FROM evidence_operation_namespace WHERE operation_id=$1`, op)
	exec(`ALTER TABLE evidence_operation_namespace ENABLE TRIGGER evidence_operation_namespace_immutable`)
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old finish accepted missing namespace")
	}
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET granted_version='v1',withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old grant accepted missing namespace")
	}
	called = false
	if err := r.WithConsent(a, 701, "v1", func(context.Context) error { called = true; return nil }); err == nil || called {
		t.Fatal("send after missing namespace")
	}
	exec(`INSERT INTO evidence_operation_namespace(operation_id,owner_user_id,source) VALUES($1,701,'intent')`, op)
	if done, err := r.finishConsentWithdrawal(a, 701); err != nil || done {
		t.Fatal("witness without external drain cleared pending", err)
	}
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old finish without drain accepted")
	}
	// Synthetic drain receipt exercises local guard only; it is not an external proof.
	exec(`INSERT INTO consent_withdrawal_drains(user_id,operation_id,owner_id,ledger_id,event_generation,event_digest) VALUES(701,$1,$2,$3,1,$4)`, op, owner, ledger, e.Digest)
	if done, err := r.finishConsentWithdrawal(a, 701); err != nil || done {
		t.Fatal("untrusted drain receipt released pending", err)
	}
	if _, err := r.db.Exec(`UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE user_id=701`); err == nil {
		t.Fatal("old SQL accepted local drain receipt")
	}
	// Simulate an already regranted historical image: retry must not revoke it.
	exec(`ALTER TABLE ai_user_consents DISABLE TRIGGER protect_unwitnessed_consent_withdrawal`)
	exec(`UPDATE ai_user_consents SET granted_version='v1',withdrawal_pending=FALSE WHERE user_id=701`)
	exec(`ALTER TABLE ai_user_consents ENABLE TRIGGER protect_unwitnessed_consent_withdrawal`)
	if err := r.beginConsentWithdrawalCandidate(a, 701, ledger, op, "v1"); err != nil {
		t.Fatal("historical retry after regrant", err)
	}
	var current string
	var stillPending bool
	if err := r.db.QueryRow(`SELECT granted_version,withdrawal_pending FROM ai_user_consents WHERE user_id=701`).Scan(&current, &stillPending); err != nil || current != "v1" || stillPending {
		t.Fatal("retry changed regrant", err)
	}
	exec(`UPDATE ai_user_consents SET granted_version=NULL,withdrawal_pending=TRUE WHERE user_id=701`)
	// The old path without any candidate still checks update suppression.
	legacy := identity.WithUser(base, 713)
	if err := r.beginConsentWithdrawal(legacy, 713); err != nil {
		t.Fatal(err)
	}
	exec(`CREATE FUNCTION suppress_finish_consent() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NOT NEW.withdrawal_pending THEN RETURN NULL; END IF; RETURN NEW; END $$`)
	exec(`CREATE TRIGGER suppress_finish_consent BEFORE UPDATE ON ai_user_consents FOR EACH ROW EXECUTE FUNCTION suppress_finish_consent()`)
	if done, err := r.finishConsentWithdrawal(legacy, 713); err == nil || done {
		t.Fatal("suppressed finish accepted")
	}
	exec(`DROP TRIGGER suppress_finish_consent ON ai_user_consents`)
	exec(`DROP FUNCTION suppress_finish_consent()`)
	// Preparing account withdrawal must not prevent a separate consent revocation.
	if err := r.RefreshWithdrawalBatchHealth(base); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareWithdrawalV2Admission(b, 702, ledger, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	if err := r.beginConsentWithdrawalCandidate(b, 702, ledger, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "v1"); err != nil {
		t.Fatal("withdrawal preparation blocked revocation", err)
	}
	// The current policy advances, but a restored/old grant can still be v1.
	exec(`UPDATE ai_consent_policy SET version='v2',description='policy 2' WHERE singleton=TRUE`)
	exec(`UPDATE ai_user_consents SET granted_version='v1' WHERE user_id=711`)
	if err := r.beginConsentWithdrawalCandidate(third, 711, ledger, "cccccccccccccccccccccccccccccccc", "v2"); err != nil {
		t.Fatal("old granted version not revoked", err)
	}
	var stored, requested string
	if err := r.db.QueryRow(`SELECT policy_version,requested_policy_version FROM consent_withdrawal_candidates WHERE user_id=711`).Scan(&stored, &requested); err != nil || stored != "v1" || requested != "v2" {
		t.Fatal("wrong granted policy recorded", err)
	}
	withoutGrant := identity.WithUser(base, 712)
	if err := r.beginConsentWithdrawalCandidate(withoutGrant, 712, ledger, "99999999999999999999999999999999", "v1"); err != nil {
		t.Fatal("known old version without grant rejected", err)
	}
}
