package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

func TestRestoreCandidateReapply(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationSchema(t, Migrate)
	base := context.Background()
	ctx := identity.WithUser(base, 701)
	for _, id := range []int{701, 702} {
		if _, err := r.db.Exec(`INSERT INTO users(id,username,password_hash) VALUES($1,$2,'fixture')`, id, fmt.Sprint(id)); err != nil {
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
	if _, err := r.db.Exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`INSERT INTO ai_consent_policy_versions(version,description) VALUES('v2','other policy')`); err != nil {
		t.Fatal(err)
	}

	ledger, request, confirmation := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	c1 := restoreevidence.Entry{LedgerID: ledger, OwnerID: owner, OperationID: "11111111111111111111111111111111", Generation: 1, Kind: "consent_withdrawn", PolicyVersion: "v1"}
	c1.Digest = restoreevidence.Digest(c1)
	c2 := restoreevidence.Entry{LedgerID: ledger, OwnerID: other, OperationID: "22222222222222222222222222222222", Generation: 2, Kind: "consent_withdrawn", PolicyVersion: "v1", Previous: c1.Digest}
	c2.Digest = restoreevidence.Digest(c2)
	for _, e := range []struct {
		user  int64
		event restoreevidence.Entry
	}{{701, c1}, {702, c2}} {
		if _, err := r.db.Exec(`INSERT INTO evidence_intents(user_id,operation_id,owner_id,ledger_id,kind,policy_version,state,attempt_generation,attempt_previous,attempt_digest,event_generation,event_digest) VALUES($1,$2,$3,$4,$5,$6,'witnessed',$7,$8,$9,$7,$9)`, e.user, e.event.OperationID, e.event.OwnerID, e.event.LedgerID, e.event.Kind, e.event.PolicyVersion, int64(e.event.Generation), e.event.Previous, e.event.Digest); err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range []struct {
		user int64
		e    restoreevidence.Entry
	}{{701, c1}, {702, c2}} {
		if _, err := r.db.Exec(`INSERT INTO consent_withdrawal_candidates(user_id,operation_id,owner_id,ledger_id,policy_version,requested_policy_version) VALUES($1,$2,$3,$4,$5,$5)`, x.user, x.e.OperationID, x.e.OwnerID, x.e.LedgerID, x.e.PolicyVersion); err != nil {
			t.Fatal(err)
		}
		if _, err := r.db.Exec(`INSERT INTO consent_withdrawal_drains(user_id,operation_id,owner_id,ledger_id,event_generation,event_digest) VALUES($1,$2,$3,$4,$5,$6)`, x.user, x.e.OperationID, x.e.OwnerID, x.e.LedgerID, int64(x.e.Generation), x.e.Digest); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.RefreshWithdrawalBatchHealth(base); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, request)
	if err != nil {
		t.Fatal(err)
	}
	var prior time.Time
	if err = r.db.QueryRow(`SELECT date_trunc('day', clock_timestamp() AT TIME ZONE 'Asia/Tokyo') AT TIME ZONE 'Asia/Tokyo' - interval '2 minutes'`).Scan(&prior); err != nil {
		t.Fatal(err)
	}
	p.RequestedAt = prior.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err = r.db.Exec(`UPDATE evidence_intents SET request_time_utc=$1 WHERE user_id=701 AND operation_id=$2`, p.RequestedAt, request); err != nil {
		t.Fatal(err)
	}
	parent := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: owner, OperationID: request, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 3, Previous: c2.Digest}
	parent.Digest = restoreevidence.WithdrawalV2Digest(parent)
	if err = r.bindWithdrawalV2Attempt(ctx, p, parent); err != nil {
		t.Fatal(err)
	}
	if _, err = r.reserveWithdrawalAdmissionCandidate(ctx, p, parent, confirmation, candidateObservation{}); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := r.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE withdrawal_admission_candidates DISABLE TRIGGER withdrawal_admission_candidates_immutable`)
	exec(`UPDATE withdrawal_admission_candidates SET logical_at=$1 WHERE user_id=701`, prior)
	exec(`ALTER TABLE withdrawal_admission_candidates ENABLE TRIGGER withdrawal_admission_candidates_immutable`)
	a := &admissionFake{head: restoreevidence.Head{LedgerID: ledger, Generation: 3, Digest: parent.Digest}, parent: parent}
	if err = evidenceflow.ReconcileAdmission(ctx, r.AdmissionJournal(), a, owner, request); err != nil {
		t.Fatal(err)
	}
	f := &admissionConfirmationFake{authority: a}
	if _, err = r.recordAdmissionConfirmationCandidate(ctx, owner, request, f); err != nil {
		t.Fatal(err)
	}
	exec(`ALTER TABLE withdrawal_admission_confirmations DISABLE TRIGGER withdrawal_admission_confirmations_immutable`)
	exec(`UPDATE withdrawal_admission_confirmations SET confirmed_at=$1,eligible_at=$2 WHERE user_id=701`, prior.Add(time.Minute), admissionNextCutoff(prior))
	exec(`ALTER TABLE withdrawal_admission_confirmations ENABLE TRIGGER withdrawal_admission_confirmations_immutable`)
	if _, err = r.materializeWithdrawalCandidate(ctx, owner, request, f); err != nil {
		t.Fatal(err)
	}
	exec(`ALTER TABLE withdrawal_materialization_candidates DISABLE TRIGGER withdrawal_materialization_candidates_immutable`)
	exec(`UPDATE withdrawal_materialization_candidates SET materialized_at=$1,eligible_at=$2 WHERE user_id=701`, prior.Add(90*time.Second), admissionNextCutoff(prior))
	exec(`ALTER TABLE withdrawal_materialization_candidates ENABLE TRIGGER withdrawal_materialization_candidates_immutable`)
	if err = r.completeWithdrawalV3Candidate(ctx, 701, admissionNextCutoff(prior)); err != nil {
		t.Fatal(err)
	}
	j := r.CompletionJournal()
	in, err := j.LoadCompletion(ctx, owner, request)
	if err != nil {
		t.Fatal(err)
	}
	completion := in.Expected
	completion.Generation = in.Admission.Generation + 1
	completion.Previous = in.Admission.Digest
	completion.Digest = restoreevidence.CompletionV4Digest(completion)
	if err = j.BindCompletion(ctx, in, completion); err != nil {
		t.Fatal(err)
	}
	input := restoreCandidateInput{RunID: "33333333333333333333333333333333", CandidateID: "44444444444444444444444444444444", Head: restoreevidence.Head{LedgerID: ledger, Generation: completion.Generation, Digest: completion.Digest}, Records: []restoreevidence.MixedRecord{{Version: 1, V1: &c1}, {Version: 1, V1: &c2}, {Version: 2, V2: &parent}, {Version: 3, V3: &in.Admission}, {Version: 4, V4: &completion}}}
	// Simulate a candidate image where post-receipt account/session changes were lost.
	exec(`UPDATE users SET is_active=TRUE WHERE id=701`)
	exec(`INSERT INTO auth_sessions(token_hash,user_id,password_hash,expires_at) VALUES('restore-test',701,'synthetic',clock_timestamp()+interval '1 day')`)
	// The fixture represents a stale restored grant predating the DB guard.
	exec(`ALTER TABLE ai_user_consents DISABLE TRIGGER protect_unwitnessed_consent_withdrawal`)
	exec(`INSERT INTO ai_user_consents(user_id,granted_version) VALUES(701,'v1'),(702,'v1')`)
	exec(`ALTER TABLE ai_user_consents ENABLE TRIGGER protect_unwitnessed_consent_withdrawal`)
	// External-first intent recovery is not implemented, including witnessed
	// intents. Its presence must stop restore rather than be silently ignored.
	exec(`INSERT INTO consent_external_intents(user_id,operation_id,owner_id,ledger_id,policy_version,requested_policy_version) VALUES(701,$1,$2,$3,'v1','v1')`, c1.OperationID, owner, ledger)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("restore ignored external-first consent intent")
	}
	exec(`ALTER TABLE consent_external_intents DISABLE TRIGGER consent_external_intents_immutable`)
	exec(`DELETE FROM consent_external_intents WHERE user_id=701`)
	exec(`ALTER TABLE consent_external_intents ENABLE TRIGGER consent_external_intents_immutable`)

	bad := input
	bad.CandidateID = "55555555555555555555555555555555"
	bad.Records = append([]restoreevidence.MixedRecord(nil), input.Records...)
	bad.Records[1] = restoreevidence.MixedRecord{Version: 1, V1: &c1}
	if r.reapplyRestoreCandidate(base, bad) == nil {
		t.Fatal("wrong owner accepted")
	}
	// A user committed while the candidate is waiting for the users lock must
	// appear in the post-lock snapshot and be rejected as unknown.
	pending, err := r.db.BeginTx(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pending.Exec(`INSERT INTO users(id,username,password_hash) VALUES(703,'concurrent','fixture')`); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- r.reapplyRestoreCandidate(base, input) }()
	deadline := time.Now().Add(4 * time.Second)
	waiting := false
	for time.Now().Before(deadline) {
		var n int
		if err = r.db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			waiting = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		pending.Rollback()
		t.Fatal("candidate did not wait on lock")
	}
	if err = pending.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = <-finished; err == nil {
		t.Fatal("concurrently committed unknown user omitted")
	}
	exec(`DELETE FROM users WHERE id=703`)
	// All versions are known: exercise only the SQL byte-budget boundary.
	budgetTx, err := r.db.BeginTx(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	var candidateBytes int64
	if err = budgetTx.QueryRow(`SELECT sum(octet_length(operation_id)::bigint+octet_length(owner_id)::bigint+octet_length(ledger_id)::bigint+octet_length(policy_version)::bigint+octet_length(requested_policy_version)::bigint) FROM consent_withdrawal_candidates`).Scan(&candidateBytes); err != nil || candidateBytes <= 0 {
		t.Fatal("candidate budget fixture", err)
	}
	if err = checkConsentCandidateBudget(base, budgetTx, 2, candidateBytes); err != nil {
		t.Fatal("exact budget rejected", err)
	}
	if err = checkConsentCandidateBudget(base, budgetTx, 2, candidateBytes-1); err == nil {
		t.Fatal("known candidates exceeding budget accepted")
	}
	if err = budgetTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Input bounds are checked before trying to lock the candidate DB.
	locker, err := r.db.BeginTx(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = locker.Exec(`LOCK TABLE users IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	oversized := input
	big := c1
	big.PolicyVersion = strings.Repeat("x", 16*1024*1024+1)
	oversized.Records = []restoreevidence.MixedRecord{{Version: 1, V1: &big}}
	limitCtx, cancel := context.WithTimeout(base, 500*time.Millisecond)
	start := time.Now()
	if r.reapplyRestoreCandidate(limitCtx, oversized) == nil || time.Since(start) > 400*time.Millisecond {
		t.Fatal("oversized input waited for DB lock")
	}
	cancel()
	oversized.Records = make([]restoreevidence.MixedRecord, 10001)
	limitCtx, cancel = context.WithTimeout(base, 500*time.Millisecond)
	start = time.Now()
	if r.reapplyRestoreCandidate(limitCtx, oversized) == nil || time.Since(start) > 400*time.Millisecond {
		t.Fatal("too many events waited for DB lock")
	}
	cancel()
	locker.Rollback()
	// Candidate rows must all be present, witnessed and match the external event.
	exec(`ALTER TABLE consent_withdrawal_candidates DISABLE TRIGGER consent_withdrawal_candidates_immutable`)
	exec(`ALTER TABLE consent_withdrawal_drains DISABLE TRIGGER consent_withdrawal_drains_immutable`)
	exec(`DELETE FROM consent_withdrawal_drains WHERE operation_id=$1`, c2.OperationID)
	exec(`ALTER TABLE consent_withdrawal_drains ENABLE TRIGGER consent_withdrawal_drains_immutable`)
	exec(`DELETE FROM consent_withdrawal_candidates WHERE operation_id=$1`, c2.OperationID)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("missing consent candidate accepted")
	}
	exec(`INSERT INTO consent_withdrawal_candidates(user_id,operation_id,owner_id,ledger_id,policy_version,requested_policy_version) VALUES(702,$1,$2,$3,'v1','v1')`, c2.OperationID, other, ledger)
	exec(`INSERT INTO consent_withdrawal_drains(user_id,operation_id,owner_id,ledger_id,event_generation,event_digest) VALUES(702,$1,$2,$3,$4,$5)`, c2.OperationID, other, ledger, int64(c2.Generation), c2.Digest)

	exec(`UPDATE consent_withdrawal_candidates SET ledger_id=repeat('f',32) WHERE operation_id=$1`, c2.OperationID)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("inconsistent consent candidate accepted")
	}
	exec(`UPDATE consent_withdrawal_candidates SET ledger_id=$1 WHERE operation_id=$2`, ledger, c2.OperationID)
	exec(`ALTER TABLE consent_withdrawal_candidates ENABLE TRIGGER consent_withdrawal_candidates_immutable`)
	exec(`UPDATE evidence_intents SET state='prepared',event_generation=NULL,event_digest=NULL WHERE operation_id=$1`, c2.OperationID)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("unwitnessed consent candidate accepted")
	}
	exec(`UPDATE evidence_intents SET state='witnessed',event_generation=attempt_generation,event_digest=attempt_digest WHERE operation_id=$1`, c2.OperationID)
	// A candidate update committed during lock wait must be visible to validation.
	exec(`ALTER TABLE consent_withdrawal_candidates DISABLE TRIGGER consent_withdrawal_candidates_immutable`)
	pendingCandidate, err := r.db.BeginTx(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pendingCandidate.Exec(`UPDATE consent_withdrawal_candidates SET requested_policy_version='unknown' WHERE operation_id=$1`, c2.OperationID); err != nil {
		t.Fatal(err)
	}
	blockedCandidate := make(chan error, 1)
	go func() { blockedCandidate <- r.reapplyRestoreCandidate(base, input) }()
	deadline = time.Now().Add(4 * time.Second)
	waiting = false
	for time.Now().Before(deadline) {
		var n int
		if err = r.db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'LOCK TABLE consent_withdrawal_candidates IN SHARE ROW EXCLUSIVE MODE%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			waiting = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		pendingCandidate.Rollback()
		t.Fatal("candidate table was not locked")
	}
	if err = pendingCandidate.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = <-blockedCandidate; err == nil {
		t.Fatal("concurrent consent candidate change omitted")
	}
	exec(`UPDATE consent_withdrawal_candidates SET requested_policy_version='v1' WHERE operation_id=$1`, c2.OperationID)
	exec(`ALTER TABLE consent_withdrawal_candidates ENABLE TRIGGER consent_withdrawal_candidates_immutable`)
	// SQL preflight must reject a huge requested version before fetching it.
	exec(`ALTER TABLE consent_withdrawal_candidates DISABLE TRIGGER consent_withdrawal_candidates_immutable`)
	exec(`UPDATE consent_withdrawal_candidates SET requested_policy_version=repeat('x',16777217) WHERE operation_id=$1`, c2.OperationID)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("oversized DB candidate accepted")
	}
	exec(`UPDATE consent_withdrawal_candidates SET requested_policy_version='v1' WHERE operation_id=$1`, c2.OperationID)
	exec(`ALTER TABLE consent_withdrawal_candidates ENABLE TRIGGER consent_withdrawal_candidates_immutable`)
	// The owner scan is bounded even when the candidate contains too many users.
	exec(`INSERT INTO users(id,username,password_hash,is_active) SELECT 100000+i,'bulk-'||i,'fixture',FALSE FROM generate_series(1,9999) i`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("oversized owner set accepted")
	}
	exec(`DELETE FROM users WHERE id>=100001 AND id<=109999`)
	// Namespace must match exact identities and references, not only counts.
	exec(`ALTER TABLE evidence_operation_namespace DISABLE TRIGGER evidence_operation_namespace_immutable`)
	exec(`UPDATE evidence_operation_namespace SET request_operation_id=repeat('9',32) WHERE operation_id=$1`, confirmation)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("wrong namespace request accepted")
	}
	exec(`UPDATE evidence_operation_namespace SET request_operation_id=$1 WHERE operation_id=$2`, request, confirmation)
	exec(`UPDATE evidence_operation_namespace SET operation_id=repeat('9',32) WHERE operation_id=$1`, c2.OperationID)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("wrong namespace operation accepted")
	}
	exec(`UPDATE evidence_operation_namespace SET operation_id=$1 WHERE operation_id=repeat('9',32)`, c2.OperationID)
	exec(`ALTER TABLE evidence_operation_namespace ENABLE TRIGGER evidence_operation_namespace_immutable`)
	exec(`INSERT INTO evidence_operation_namespace(operation_id,owner_user_id,source) VALUES(repeat('9',32),999999,'intent')`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("orphan namespace owner accepted")
	}
	exec(`ALTER TABLE evidence_operation_namespace DISABLE TRIGGER evidence_operation_namespace_immutable`)
	exec(`DELETE FROM evidence_operation_namespace WHERE operation_id=repeat('9',32)`)
	exec(`ALTER TABLE evidence_operation_namespace ENABLE TRIGGER evidence_operation_namespace_immutable`)
	// DB-local unconfirmed work and unrepresented receipts fail closed.
	exec(`INSERT INTO ai_usage_operations(user_id,operation_id) VALUES(701,'pending-usage')`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("unresolved usage accepted")
	}
	exec(`DELETE FROM ai_usage_operations WHERE operation_id='pending-usage'`)
	extra := restoreevidence.Entry{LedgerID: ledger, OwnerID: other, OperationID: "77777777777777777777777777777777", Generation: 6, Kind: "consent_withdrawn", PolicyVersion: "v1", Previous: completion.Digest}
	extra.Digest = restoreevidence.Digest(extra)
	exec(`INSERT INTO evidence_intents(user_id,operation_id,owner_id,ledger_id,kind,policy_version,state,attempt_generation,attempt_previous,attempt_digest,event_generation,event_digest) VALUES(702,$1,$2,$3,$4,$5,'witnessed',$6,$7,$8,$6,$8)`, extra.OperationID, other, ledger, extra.Kind, extra.PolicyVersion, int64(extra.Generation), extra.Previous, extra.Digest)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("DB witnessed consent missing from external head accepted")
	}
	exec(`DELETE FROM evidence_intents WHERE operation_id=$1`, extra.OperationID)
	exec(`ALTER TABLE evidence_operation_namespace DISABLE TRIGGER evidence_operation_namespace_immutable`)
	exec(`DELETE FROM evidence_operation_namespace WHERE operation_id=$1`, extra.OperationID)
	exec(`ALTER TABLE evidence_operation_namespace ENABLE TRIGGER evidence_operation_namespace_immutable`)
	exec(`INSERT INTO evidence_intents(user_id,operation_id,owner_id,ledger_id,kind,policy_version,format_version,request_time_utc) VALUES(702,repeat('8',32),$1,$2,'withdrawal_requested','',2,$3)`, other, ledger, p.RequestedAt)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("unrepresented prepared v2 accepted")
	}
	exec(`DELETE FROM evidence_intents WHERE operation_id=repeat('8',32)`)
	exec(`ALTER TABLE evidence_operation_namespace DISABLE TRIGGER evidence_operation_namespace_immutable`)
	exec(`DELETE FROM evidence_operation_namespace WHERE operation_id=repeat('8',32)`)
	exec(`ALTER TABLE evidence_operation_namespace ENABLE TRIGGER evidence_operation_namespace_immutable`)
	// A later grant conflicts with the unconditional candidate hold guard.
	later := restoreevidence.Entry{LedgerID: ledger, OwnerID: other, OperationID: "55555555555555555555555555555555", Kind: "consent_granted", PolicyVersion: "v1", Generation: completion.Generation + 1, Previous: completion.Digest}
	later.Digest = restoreevidence.Digest(later)
	exec(`INSERT INTO evidence_intents(user_id,operation_id,owner_id,ledger_id,kind,policy_version,state,attempt_generation,attempt_previous,attempt_digest,event_generation,event_digest) VALUES(702,$1,$2,$3,$4,$5,'witnessed',$6,$7,$8,$6,$8)`, later.OperationID, other, ledger, later.Kind, later.PolicyVersion, int64(later.Generation), later.Previous, later.Digest)
	regrant := input
	regrant.Records = append(append([]restoreevidence.MixedRecord{}, input.Records...), restoreevidence.MixedRecord{Version: 1, V1: &later})
	regrant.Head.Generation = later.Generation
	regrant.Head.Digest = later.Digest
	if r.reapplyRestoreCandidate(base, regrant) == nil {
		t.Fatal("later grant with held candidate accepted")
	}
	exec(`DELETE FROM evidence_intents WHERE operation_id=$1`, later.OperationID)
	exec(`ALTER TABLE evidence_operation_namespace DISABLE TRIGGER evidence_operation_namespace_immutable`)
	exec(`DELETE FROM evidence_operation_namespace WHERE operation_id=$1`, later.OperationID)
	exec(`ALTER TABLE evidence_operation_namespace ENABLE TRIGGER evidence_operation_namespace_immutable`)
	// A missing immutable attempt cannot be recreated from external evidence.
	exec(`CREATE TABLE saved_completion_attempt AS SELECT * FROM withdrawal_completion_attempts WHERE user_id=701`)
	exec(`ALTER TABLE withdrawal_completion_attempts DISABLE TRIGGER withdrawal_completion_attempts_immutable`)
	exec(`DELETE FROM withdrawal_completion_attempts WHERE user_id=701`)
	exec(`ALTER TABLE withdrawal_completion_attempts ENABLE TRIGGER withdrawal_completion_attempts_immutable`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("missing old receipt accepted")
	}
	exec(`INSERT INTO withdrawal_completion_attempts SELECT * FROM saved_completion_attempt`)
	exec(`DROP TABLE saved_completion_attempt`)
	// Unknown users or unresolved sends fail before any mutation.
	exec(`INSERT INTO users(id,username,password_hash) VALUES(703,'unknown','fixture')`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("unknown user accepted")
	}
	exec(`DELETE FROM users WHERE id=703`)
	exec(`ALTER TABLE ai_consent_inflight DISABLE TRIGGER protect_unwitnessed_consent_send`)
	exec(`INSERT INTO ai_consent_inflight(id,user_id,version) VALUES('unknown-send',701,'v1')`)
	exec(`ALTER TABLE ai_consent_inflight ENABLE TRIGGER protect_unwitnessed_consent_send`)

	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("inflight accepted")
	}
	exec(`DELETE FROM ai_consent_inflight WHERE id='unknown-send'`)
	exec(`CREATE FUNCTION fail_restore() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'failure'; END $$`)
	exec(`CREATE TRIGGER fail_restore BEFORE INSERT ON restore_candidate_runs FOR EACH ROW EXECUTE FUNCTION fail_restore()`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("failed transaction accepted")
	}
	var active bool
	var sessions int
	if err = r.db.QueryRow(`SELECT is_active,(SELECT count(*) FROM auth_sessions WHERE user_id=701) FROM users WHERE id=701`).Scan(&active, &sessions); err != nil || !active || sessions != 1 {
		t.Fatal("partial changes after rollback", err)
	}
	exec(`DROP TRIGGER fail_restore ON restore_candidate_runs`)
	exec(`DROP FUNCTION fail_restore()`)
	exec(`CREATE FUNCTION tamper_restore() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE users SET is_active=TRUE WHERE id=701; RETURN NEW; END $$`)
	exec(`CREATE TRIGGER tamper_restore AFTER INSERT ON restore_candidate_runs FOR EACH ROW EXECUTE FUNCTION tamper_restore()`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("receipt trigger tampering accepted")
	}
	if err = r.db.QueryRow(`SELECT is_active,(SELECT count(*) FROM auth_sessions WHERE user_id=701) FROM users WHERE id=701`).Scan(&active, &sessions); err != nil || !active || sessions != 1 {
		t.Fatal("tamper rollback failed", err)
	}
	exec(`DROP TRIGGER tamper_restore ON restore_candidate_runs`)
	exec(`DROP FUNCTION tamper_restore()`)
	// A different but known requested version changes the plan identity.
	exec(`ALTER TABLE consent_withdrawal_candidates DISABLE TRIGGER consent_withdrawal_candidates_immutable`)
	exec(`CREATE FUNCTION tamper_candidate_version() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE consent_withdrawal_candidates SET requested_policy_version='v2' WHERE user_id=702; RETURN NEW; END $$`)
	exec(`CREATE TRIGGER tamper_candidate_version AFTER INSERT ON restore_candidate_runs FOR EACH ROW EXECUTE FUNCTION tamper_candidate_version()`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("known candidate version changed by trigger")
	}
	var requested string
	if err = r.db.QueryRow(`SELECT requested_policy_version FROM consent_withdrawal_candidates WHERE user_id=702`).Scan(&requested); err != nil || requested != "v1" {
		t.Fatal("candidate version rollback failed", err)
	}
	exec(`DROP TRIGGER tamper_candidate_version ON restore_candidate_runs`)
	exec(`DROP FUNCTION tamper_candidate_version()`)
	exec(`ALTER TABLE consent_withdrawal_candidates ENABLE TRIGGER consent_withdrawal_candidates_immutable`)
	exec(`CREATE FUNCTION tamper_other_withdrawal() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO withdrawal_requests(user_id) VALUES(702); RETURN NEW; END $$`)
	exec(`CREATE TRIGGER tamper_other_withdrawal AFTER INSERT ON restore_candidate_runs FOR EACH ROW EXECUTE FUNCTION tamper_other_withdrawal()`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("other owner withdrawal inserted by trigger")
	}
	var unexpected int
	if err = r.db.QueryRow(`SELECT count(*) FROM withdrawal_requests WHERE user_id=702`).Scan(&unexpected); err != nil || unexpected != 0 {
		t.Fatal("other owner rollback failed", err)
	}
	exec(`DROP TRIGGER tamper_other_withdrawal ON restore_candidate_runs`)
	exec(`DROP FUNCTION tamper_other_withdrawal()`)
	for _, deferred := range []bool{false, true} {
		exec(`CREATE FUNCTION tamper_external_intent() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO consent_external_intents(user_id,operation_id,owner_id,ledger_id,policy_version,requested_policy_version) SELECT user_id,operation_id,owner_id,ledger_id,policy_version,policy_version FROM evidence_intents WHERE user_id=701 AND operation_id='11111111111111111111111111111111'; RETURN NEW; END $$`)
		if deferred {
			exec(`CREATE CONSTRAINT TRIGGER tamper_external_intent AFTER INSERT ON restore_candidate_runs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION tamper_external_intent()`)
		} else {
			exec(`CREATE TRIGGER tamper_external_intent AFTER INSERT ON restore_candidate_runs FOR EACH ROW EXECUTE FUNCTION tamper_external_intent()`)
		}
		if r.reapplyRestoreCandidate(base, input) == nil {
			t.Fatalf("trigger external intent accepted (deferred=%v)", deferred)
		}
		var intents, runs int
		var granted sql.NullString
		var pending bool
		if err = r.db.QueryRow(`SELECT (SELECT count(*) FROM consent_external_intents),(SELECT count(*) FROM restore_candidate_runs),is_active,(SELECT count(*) FROM auth_sessions WHERE user_id=701),(SELECT granted_version FROM ai_user_consents WHERE user_id=701),(SELECT withdrawal_pending FROM ai_user_consents WHERE user_id=701) FROM users WHERE id=701`).Scan(&intents, &runs, &active, &sessions, &granted, &pending); err != nil || intents != 0 || runs != 0 || !active || sessions != 1 || !granted.Valid || granted.String != "v1" || pending {
			t.Fatalf("external intent trigger rollback failed (deferred=%v): %v", deferred, err)
		}
		exec(`DROP TRIGGER tamper_external_intent ON restore_candidate_runs`)
		exec(`DROP FUNCTION tamper_external_intent()`)
	}
	exec(`CREATE FUNCTION tamper_second_run() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO restore_candidate_runs(run_id,candidate_id,ledger_id,head_generation,head_digest,plan_digest) VALUES(repeat('9',32),repeat('8',32),NEW.ledger_id,NEW.head_generation,NEW.head_digest,NEW.plan_digest); RETURN NEW; END $$`)
	exec(`CREATE TRIGGER tamper_second_run AFTER INSERT ON restore_candidate_runs FOR EACH ROW WHEN (NEW.run_id = '33333333333333333333333333333333') EXECUTE FUNCTION tamper_second_run()`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("second run inserted by trigger")
	}
	exec(`DROP TRIGGER tamper_second_run ON restore_candidate_runs`)
	exec(`DROP FUNCTION tamper_second_run()`)
	if err = r.reapplyRestoreCandidate(base, input); err != nil {
		t.Fatal("apply", err)
	}
	var safe, withdrawn bool
	if err = r.db.QueryRow(`SELECT NOT is_active AND NOT EXISTS(SELECT 1 FROM auth_sessions WHERE user_id=701),(SELECT granted_version IS NULL AND withdrawal_pending FROM ai_user_consents WHERE user_id=701) FROM users WHERE id=701`).Scan(&safe, &withdrawn); err != nil || !safe || !withdrawn {
		t.Fatal("reapplication incomplete", err)
	}
	_, secondErr := r.db.Exec(`INSERT INTO restore_candidate_runs(run_id,candidate_id,ledger_id,head_generation,head_digest,plan_digest) SELECT repeat('9',32),repeat('8',32),ledger_id,head_generation,head_digest,plan_digest FROM restore_candidate_runs`)
	var pgErr *pgconn.PgError
	if !errors.As(secondErr, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "restore_candidate_runs_singleton" {
		t.Fatalf("singleton did not reject distinct run: %v", secondErr)
	}
	if _, err = r.db.Exec(`UPDATE restore_candidate_runs SET plan_digest=repeat('f',64)`); err == nil {
		t.Fatal("mutable run receipt")
	}

	if err = r.reapplyRestoreCandidate(base, input); err != nil {
		t.Fatal("lost response exact retry", err)
	}
	exec(`ALTER TABLE consent_withdrawal_candidates DISABLE TRIGGER consent_withdrawal_candidates_immutable`)
	exec(`UPDATE consent_withdrawal_candidates SET requested_policy_version='v2' WHERE user_id=702`)
	exec(`ALTER TABLE consent_withdrawal_candidates ENABLE TRIGGER consent_withdrawal_candidates_immutable`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("known version change across retry accepted")
	}
	exec(`ALTER TABLE consent_withdrawal_candidates DISABLE TRIGGER consent_withdrawal_candidates_immutable`)
	exec(`UPDATE consent_withdrawal_candidates SET requested_policy_version='v1' WHERE user_id=702`)
	exec(`ALTER TABLE consent_withdrawal_candidates ENABLE TRIGGER consent_withdrawal_candidates_immutable`)
	bad = input
	bad.RunID = "66666666666666666666666666666666"
	bad.CandidateID = "55555555555555555555555555555555"
	if r.reapplyRestoreCandidate(base, bad) == nil {
		t.Fatal("second candidate on same DB accepted")
	}
	bad = input
	bad.CandidateID = "55555555555555555555555555555555"
	if r.reapplyRestoreCandidate(base, bad) == nil {
		t.Fatal("changed candidate accepted")
	}
	bad = input
	bad.Head.Digest = fmt.Sprintf("%064d", 0)
	if r.reapplyRestoreCandidate(base, bad) == nil {
		t.Fatal("changed head accepted")
	}
	exec(`ALTER TABLE withdrawal_completion_candidates DISABLE TRIGGER withdrawal_completion_candidates_immutable`)
	exec(`UPDATE withdrawal_completion_candidates SET ledger_id=repeat('f',32) WHERE user_id=701`)
	exec(`ALTER TABLE withdrawal_completion_candidates ENABLE TRIGGER withdrawal_completion_candidates_immutable`)
	if r.reapplyRestoreCandidate(base, input) == nil {
		t.Fatal("changed receipt accepted")
	}
}
