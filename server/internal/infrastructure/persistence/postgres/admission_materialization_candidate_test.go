package postgres

import (
	"context"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
	"os"
	"testing"
	"time"
)

func TestWithdrawalMaterializationCandidateAndBatch(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	base := context.Background()
	ctx := identity.WithUser(base, 701)
	other := identity.WithUser(base, 702)
	ledger, op, confirmation := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := r.RefreshWithdrawalBatchHealth(base); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, op)
	if err != nil {
		t.Fatal(err)
	}
	var prior time.Time
	if err = r.db.DB.QueryRowContext(base, `SELECT date_trunc('day', clock_timestamp() AT TIME ZONE 'Asia/Tokyo') AT TIME ZONE 'Asia/Tokyo' - interval '2 minutes'`).Scan(&prior); err != nil {
		t.Fatal(err)
	}
	p.RequestedAt = prior.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err = r.db.DB.ExecContext(base, `UPDATE evidence_intents SET request_time_utc=$1 WHERE user_id=701 AND operation_id=$2`, p.RequestedAt, op); err != nil {
		t.Fatal(err)
	}
	parent := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: p.OwnerID, OperationID: op, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
	parent.Digest = restoreevidence.WithdrawalV2Digest(parent)
	if err = r.bindWithdrawalV2Attempt(ctx, p, parent); err != nil {
		t.Fatal(err)
	}
	if _, err = r.reserveWithdrawalAdmissionCandidate(ctx, p, parent, confirmation, candidateObservation{}); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_candidates DISABLE TRIGGER withdrawal_admission_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_admission_candidates SET logical_at=$1 WHERE user_id=701`, prior); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_candidates ENABLE TRIGGER withdrawal_admission_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	a := &admissionFake{head: restoreevidence.Head{LedgerID: ledger, Generation: 1, Digest: parent.Digest}, parent: parent}
	if err = evidenceflow.ReconcileAdmission(ctx, r.AdmissionJournal(), a, p.OwnerID, op); err != nil {
		t.Fatal(err)
	}
	fake := &admissionConfirmationFake{authority: a}
	if _, err = r.recordAdmissionConfirmationCandidate(ctx, p.OwnerID, op, fake); err != nil {
		t.Fatal(err)
	}
	// Owner-only fixture: materialization happens on the next JST day.
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_confirmations DISABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_admission_confirmations SET confirmed_at=$1, eligible_at=$2 WHERE user_id=701`, prior.Add(time.Minute), admissionNextCutoff(prior)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_confirmations ENABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	fake.calls = 0
	if _, err = r.materializeWithdrawalCandidate(other, p.OwnerID, op, fake); err == nil || fake.calls != 0 {
		t.Fatal("other owner observed")
	}
	if _, err = r.db.DB.ExecContext(base, `INSERT INTO withdrawal_requests(user_id) VALUES(701)`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.materializeWithdrawalCandidate(ctx, p.OwnerID, op, fake); err == nil {
		t.Fatal("legacy request accepted")
	}
	if _, err = r.db.DB.ExecContext(base, `DELETE FROM withdrawal_requests WHERE user_id=701`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `CREATE FUNCTION suppress_materialization() RETURNS trigger AS $$ BEGIN RETURN NULL; END $$ LANGUAGE plpgsql; CREATE TRIGGER suppress_materialization BEFORE INSERT ON withdrawal_materialization_candidates FOR EACH ROW EXECUTE FUNCTION suppress_materialization()`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.materializeWithdrawalCandidate(ctx, p.OwnerID, op, fake); err == nil {
		t.Fatal("suppressed receipt accepted")
	}
	var count int
	if err = r.db.DB.QueryRowContext(base, `SELECT count(*) FROM withdrawal_requests WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatal("failed receipt left request")
	}
	if _, err = r.db.DB.ExecContext(base, `DROP TRIGGER suppress_materialization ON withdrawal_materialization_candidates; DROP FUNCTION suppress_materialization()`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		value materializationCandidate
		err   error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			value, e := r.materializeWithdrawalCandidate(ctx, p.OwnerID, op, &admissionConfirmationFake{authority: a})
			results <- result{value, e}
		}()
	}
	one, two := <-results, <-results
	first, retry := one.value, two.value
	if one.err != nil || two.err != nil || !first.EligibleAt.Equal(retry.EligibleAt) || !first.MaterializedAt.Equal(retry.MaterializedAt) {
		t.Fatalf("concurrent retry changed: %v %v", one.err, two.err)
	}
	if !first.EligibleAt.Equal(admissionNextCutoff(first.MaterializedAt)) {
		t.Fatal("eligibility did not use materialization time")
	}
	var dbEligible time.Time
	if err = r.db.DB.QueryRowContext(base, `SELECT eligible_at FROM withdrawal_materialization_candidates WHERE user_id=701`).Scan(&dbEligible); err != nil || !dbEligible.Equal(first.EligibleAt) || !dbEligible.After(admissionNextCutoff(prior)) {
		t.Fatal("cross-day materialization cutoff mismatch", err)
	}
	if err = r.RunWithdrawalBatch(base, first.EligibleAt.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = r.completeWithdrawal(base, 701, first.EligibleAt.Add(24*time.Hour)); err == nil {
		t.Fatal("legacy locked path accepted v3")
	}
	if err = r.runWithdrawalV3BatchCandidate(base, first.EligibleAt); err == nil {
		t.Fatal("future cutoff accepted")
	}
	if err = r.completeWithdrawalV3Candidate(base, 701, first.EligibleAt); err == nil {
		t.Fatal("future cutoff accepted under lock")
	}
	// Leave room for small host/database clock differences.
	if err = r.runWithdrawalV3BatchCandidate(base, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	var active bool
	if err = r.db.DB.QueryRowContext(base, `SELECT is_active FROM users WHERE id=701`).Scan(&active); err != nil || !active {
		t.Fatal("processed before eligibility")
	}
	if _, err = r.db.DB.ExecContext(base, `INSERT INTO auth_sessions(token_hash,user_id,password_hash,expires_at) VALUES('candidate-session',701,'synthetic',clock_timestamp()+interval '1 day')`); err != nil {
		t.Fatal(err)
	}
	// Simulate a partial restore that lost only the materialization receipt.
	if _, err = r.db.DB.ExecContext(base, `CREATE TABLE test_saved_materialization AS SELECT * FROM withdrawal_materialization_candidates WHERE user_id=701; ALTER TABLE withdrawal_materialization_candidates DISABLE TRIGGER withdrawal_materialization_candidates_immutable; DELETE FROM withdrawal_materialization_candidates WHERE user_id=701; ALTER TABLE withdrawal_materialization_candidates ENABLE TRIGGER withdrawal_materialization_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if err = r.RunWithdrawalBatch(base, first.EligibleAt.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = r.completeWithdrawal(base, 701, first.EligibleAt.Add(24*time.Hour)); err == nil {
		t.Fatal("legacy locked path accepted incomplete v3 receipt")
	}
	var completed bool
	if err = r.db.DB.QueryRowContext(base, `SELECT u.is_active, w.completed_at IS NOT NULL,(SELECT count(*) FROM auth_sessions WHERE user_id=701) FROM users u JOIN withdrawal_requests w ON w.user_id=u.id WHERE u.id=701`).Scan(&active, &completed, &count); err != nil || !active || completed || count != 1 {
		t.Fatalf("legacy batch processed incomplete v3: %v", err)
	}
	if _, err = r.db.DB.ExecContext(base, `INSERT INTO withdrawal_materialization_candidates SELECT * FROM test_saved_materialization; DROP TABLE test_saved_materialization`); err != nil {
		t.Fatal(err)
	}
	// Move materialization into the previous day to exercise the eligible path.
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_materialization_candidates DISABLE TRIGGER withdrawal_materialization_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_materialization_candidates SET materialized_at=$1,eligible_at=$2 WHERE user_id=701`, prior.Add(90*time.Second), admissionNextCutoff(prior)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_materialization_candidates ENABLE TRIGGER withdrawal_materialization_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	cutoff := admissionNextCutoff(prior)
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_materialization_candidates DISABLE TRIGGER withdrawal_materialization_candidates_immutable; UPDATE withdrawal_materialization_candidates SET digest=repeat('a',64) WHERE user_id=701; ALTER TABLE withdrawal_materialization_candidates ENABLE TRIGGER withdrawal_materialization_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if err = r.runWithdrawalV3BatchCandidate(base, cutoff); err == nil {
		t.Fatal("mismatched receipt processed")
	}
	if err = r.db.DB.QueryRowContext(base, `SELECT is_active FROM users WHERE id=701`).Scan(&active); err != nil || !active {
		t.Fatal("mismatched receipt deactivated user")
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_materialization_candidates DISABLE TRIGGER withdrawal_materialization_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_materialization_candidates SET digest=$1 WHERE user_id=701`, a.event.Digest); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_materialization_candidates ENABLE TRIGGER withdrawal_materialization_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_confirmations DISABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_admission_confirmations SET confirmed_at=$1 WHERE user_id=701`, prior.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_confirmations ENABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if err = r.runWithdrawalV3BatchCandidate(base, cutoff); err == nil {
		t.Fatal("reversed confirmation accepted")
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_confirmations DISABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_admission_confirmations SET confirmed_at=$1 WHERE user_id=701`, prior.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_confirmations ENABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ table, action string }{{"users", "UPDATE"}, {"auth_sessions", "DELETE"}, {"withdrawal_requests", "UPDATE"}, {"withdrawal_completion_candidates", "INSERT"}} {
		if _, err = r.db.DB.ExecContext(base, `CREATE FUNCTION suppress_batch_change() RETURNS trigger AS $$ BEGIN RETURN NULL; END $$ LANGUAGE plpgsql`); err != nil {
			t.Fatal(err)
		}
		if _, err = r.db.DB.ExecContext(base, `CREATE TRIGGER suppress_batch_change BEFORE `+tc.action+` ON `+tc.table+` FOR EACH ROW EXECUTE FUNCTION suppress_batch_change()`); err != nil {
			t.Fatal(err)
		}
		if err = r.runWithdrawalV3BatchCandidate(base, cutoff); err == nil {
			t.Fatalf("%s suppression accepted", tc.table)
		}
		var completed bool
		if err = r.db.DB.QueryRowContext(base, `SELECT u.is_active, w.completed_at IS NOT NULL,(SELECT count(*) FROM auth_sessions WHERE user_id=701) FROM users u JOIN withdrawal_requests w ON w.user_id=u.id WHERE u.id=701`).Scan(&active, &completed, &count); err != nil || !active || completed || count != 1 {
			t.Fatalf("%s did not roll back: %v", tc.table, err)
		}
		if _, err = r.db.DB.ExecContext(base, `DROP TRIGGER suppress_batch_change ON `+tc.table+`; DROP FUNCTION suppress_batch_change()`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = r.db.DB.ExecContext(base, `CREATE FUNCTION alter_completion_namespace() RETURNS trigger AS $$ BEGIN IF NEW.source='withdrawal_completion' THEN NEW.request_operation_id=repeat('e',32); END IF; RETURN NEW; END $$ LANGUAGE plpgsql; CREATE TRIGGER alter_completion_namespace BEFORE INSERT ON evidence_operation_namespace FOR EACH ROW EXECUTE FUNCTION alter_completion_namespace()`); err != nil {
		t.Fatal(err)
	}
	if err = r.completeWithdrawalV3Candidate(base, 701, cutoff); err == nil {
		t.Fatal("modified namespace accepted")
	}
	if err = r.db.DB.QueryRowContext(base, `SELECT u.is_active,w.completed_at IS NOT NULL,(SELECT count(*) FROM auth_sessions WHERE user_id=701) FROM users u JOIN withdrawal_requests w ON w.user_id=u.id WHERE u.id=701`).Scan(&active, &completed, &count); err != nil || !active || completed || count != 1 {
		t.Fatal("modified namespace did not rollback", err)
	}
	if _, err = r.db.DB.ExecContext(base, `DROP TRIGGER alter_completion_namespace ON evidence_operation_namespace; DROP FUNCTION alter_completion_namespace()`); err != nil {
		t.Fatal(err)
	}
	concurrent := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { concurrent <- r.completeWithdrawalV3Candidate(base, 701, cutoff) }()
	}
	firstErr, secondErr := <-concurrent, <-concurrent
	if firstErr != nil && secondErr != nil {
		t.Fatalf("neither concurrent completion succeeded: %v %v", firstErr, secondErr)
	}
	if err = r.db.DB.QueryRowContext(base, `SELECT is_active FROM users WHERE id=701`).Scan(&active); err != nil || active {
		t.Fatal("did not deactivate")
	}
	if err = r.db.DB.QueryRowContext(base, `SELECT count(*) FROM auth_sessions WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatal("session retained")
	}
	var completedAt time.Time
	if err = r.db.DB.QueryRowContext(base, `SELECT completed_at FROM withdrawal_requests WHERE user_id=701`).Scan(&completedAt); err != nil || completedAt.Before(cutoff) {
		t.Fatal("completed before eligibility", err)
	}
	var receiptCount int
	var materializationCount int
	if err = r.db.DB.QueryRowContext(base, `SELECT count(*) FROM withdrawal_completion_candidates c JOIN evidence_operation_namespace n ON n.operation_id=c.completion_operation_id WHERE c.user_id=701 AND c.request_operation_id=$1 AND c.confirmation_operation_id=$2 AND c.processed_at=$3 AND n.source='withdrawal_completion'`, op, confirmation, completedAt).Scan(&receiptCount); err != nil || receiptCount != 1 {
		t.Fatal("missing or inconsistent completion evidence", err)
	}
	if err = r.completeWithdrawalV3Candidate(base, 701, cutoff); err != nil {
		t.Fatal("completion retry", err)
	}
	checkCompletionJournal(t, ctx, other, r, p.OwnerID, op)
	// A partial restore may lose the request while retaining both receipts.
	if _, err = r.db.DB.ExecContext(base, `DELETE FROM withdrawal_requests WHERE user_id=701`); err != nil {
		t.Fatal(err)
	}
	if err = r.runWithdrawalV3BatchCandidate(base, cutoff); err == nil {
		t.Fatal("batch ignored missing request")
	}
	if err = r.db.DB.QueryRowContext(base, `SELECT u.is_active,(SELECT count(*) FROM auth_sessions WHERE user_id=701),(SELECT count(*) FROM withdrawal_materialization_candidates WHERE user_id=701),(SELECT count(*) FROM withdrawal_completion_candidates WHERE user_id=701) FROM users u WHERE id=701`).Scan(&active, &count, &materializationCount, &receiptCount); err != nil || active || count != 0 || materializationCount != 1 || receiptCount != 1 {
		t.Fatal("missing request altered completion", err)
	}
	if _, err = r.db.DB.ExecContext(base, `INSERT INTO withdrawal_requests(user_id,requested_at,completed_at) VALUES(701,$1,$2)`, prior, completedAt); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `INSERT INTO evidence_operation_namespace(operation_id,owner_user_id,source,request_operation_id) VALUES(repeat('e',32),701,'withdrawal_completion',$1)`, op); err == nil {
		t.Fatal("second completion operation accepted")
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_requests SET requested_at=requested_at + interval '1 second' WHERE user_id=701`); err != nil {
		t.Fatal(err)
	}
	if err = r.runWithdrawalV3BatchCandidate(base, cutoff); err == nil {
		t.Fatal("changed request time accepted")
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_requests SET requested_at=requested_at - interval '1 second' WHERE user_id=701; ALTER TABLE withdrawal_admission_confirmations DISABLE TRIGGER withdrawal_admission_confirmations_immutable; UPDATE withdrawal_admission_confirmations SET confirmed_at=logical_at-interval '1 second' FROM withdrawal_admission_candidates c WHERE withdrawal_admission_confirmations.user_id=c.user_id AND withdrawal_admission_confirmations.user_id=701; ALTER TABLE withdrawal_admission_confirmations ENABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if err = r.runWithdrawalV3BatchCandidate(base, cutoff); err == nil {
		t.Fatal("reversed confirmation time accepted")
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_confirmations DISABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_admission_confirmations SET confirmed_at=$1 WHERE user_id=701`, prior.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_confirmations ENABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_completion_attempts DISABLE TRIGGER withdrawal_completion_attempts_immutable; DELETE FROM withdrawal_completion_attempts WHERE user_id=701; ALTER TABLE withdrawal_completion_attempts ENABLE TRIGGER withdrawal_completion_attempts_immutable; ALTER TABLE withdrawal_completion_candidates DISABLE TRIGGER withdrawal_completion_candidates_immutable; DELETE FROM withdrawal_completion_candidates WHERE user_id=701; ALTER TABLE withdrawal_completion_candidates ENABLE TRIGGER withdrawal_completion_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if err = r.completeWithdrawalV3Candidate(base, 701, cutoff); err == nil {
		t.Fatal("missing completion receipt accepted")
	}
	if err = r.runWithdrawalV3BatchCandidate(base, cutoff); err == nil {
		t.Fatal("batch ignored missing completion receipt")
	}
}
