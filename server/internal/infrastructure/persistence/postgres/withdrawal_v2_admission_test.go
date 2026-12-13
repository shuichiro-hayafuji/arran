package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

func TestWithdrawalV2AdmissionPreparation(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	a := identity.WithUser(ctx, 701)
	b := identity.WithUser(ctx, 702)
	ledger := "0123456789abcdef0123456789abcdef"
	op := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	// The exclusive batch boundary lock keeps preparation from assigning its
	// timestamp until after the currently active boundary transaction completes.
	gate, err := r.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	if _, err = gate.ExecContext(ctx, `SELECT pg_advisory_xact_lock(1634890337,1)`); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithTimeout(a, 150*time.Millisecond)
	defer cancel()
	if _, err = r.prepareWithdrawalV2Admission(cancelled, 701, ledger, op); err == nil {
		t.Fatal("cancelled boundary wait accepted")
	}
	var n int
	if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM evidence_intents WHERE operation_id=$1`, op).Scan(&n); err != nil || n != 0 {
		t.Fatalf("cancelled transaction persisted: %d %v", n, err)
	}
	result := make(chan struct {
		p   withdrawalV2Payload
		err error
	}, 2)
	for i := 0; i < 2; i++ {
		go func() {
			p, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op)
			result <- struct {
				p   withdrawalV2Payload
				err error
			}{p, err}
		}()
	}
	select {
	case <-result:
		t.Fatal("prepared while boundary held")
	case <-time.After(150 * time.Millisecond):
	}
	var beforeRelease time.Time
	if err = gate.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&beforeRelease); err != nil {
		t.Fatal(err)
	}
	if err = gate.Commit(); err != nil {
		t.Fatal(err)
	}
	out := <-result
	if out.err != nil {
		t.Fatal(out.err)
	}
	other := <-result
	if other.err != nil || other.p != out.p {
		t.Fatalf("concurrent same-ID preparation differs: %+v %v", other.p, other.err)
	}
	when, err := time.Parse(time.RFC3339Nano, out.p.RequestedAt)
	if err != nil || when.Before(beforeRelease) {
		t.Fatalf("timestamp not captured after boundary: %s %v", out.p.RequestedAt, err)
	}
	// A batch invoked across the next Japanese midnight cannot consume this
	// prepared row: only withdrawal_requests are eligible for logical deletion.
	jst := time.FixedZone("Asia/Tokyo", 9*60*60)
	local := when.In(jst)
	next := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, jst)
	if err = r.RunWithdrawalBatch(ctx, next); err != nil {
		t.Fatal(err)
	}
	var active bool
	if err = r.db.DB.QueryRowContext(ctx, `SELECT is_active FROM users WHERE id=701`).Scan(&active); err != nil || !active {
		t.Fatal("preparation triggered withdrawal")
	}
	if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM withdrawal_requests WHERE user_id=701`).Scan(&n); err != nil || n != 0 {
		t.Fatal("preparation accepted request")
	}
	again, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op)
	if err != nil || again != out.p {
		t.Fatalf("same ID retry changed payload: %+v %v", again, err)
	}
	// Response recovery is a read of the earlier payload, not a new admission.
	// Health can expire and another send can start after preparation commits.
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE withdrawal_batch_health SET checked_at='epoch' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO ai_consent_inflight(id,user_id,version) VALUES('later-send',701,'v1')`); err != nil {
		t.Fatal(err)
	}
	again, err = r.prepareWithdrawalV2Admission(a, 701, ledger, op)
	if err != nil || again != out.p {
		t.Fatalf("response recovery with stale health and new work: %+v %v", again, err)
	}
	if _, err = r.prepareWithdrawalV2Admission(a, 701, "ffffffffffffffffffffffffffffffff", op); err == nil {
		t.Fatal("different ledger accepted on recovery")
	}
	if _, err = r.prepareWithdrawalV2Admission(a, 701, ledger, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"); err == nil {
		t.Fatal("new ID created while busy and unhealthy")
	}
	if _, err = r.db.DB.ExecContext(ctx, `DELETE FROM ai_consent_inflight WHERE id='later-send'`); err != nil {
		t.Fatal(err)
	}
	if err = r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = r.prepareWithdrawalV2Admission(b, 701, ledger, op); err == nil {
		t.Fatal("other user prepared for owner")
	}
	if _, err = r.prepareWithdrawalV2Admission(b, 702, ledger, op); err == nil {
		t.Fatal("other owner reused operation ID")
	}
	if _, err = r.prepareWithdrawalV2Admission(a, 701, ledger, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"); err == nil {
		t.Fatal("different ID changed preparation")
	}
	// The gate stays closed after preparation. This does not prove that older
	// images, direct SQL, other hosts or unknown writers are fenced.
	work, err := r.db.DB.BeginTx(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = lockActiveWithdrawalUser(a, work, 701); !errors.Is(err, identity.ErrWithdrawalPreparing) {
		work.Rollback()
		t.Fatalf("prepared owner not gated: %v", err)
	}
	if err = work.Rollback(); err != nil {
		t.Fatal(err)
	}
}

func TestWithdrawalV2AdmissionModifiedTimeRollsBack(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := identity.WithUser(context.Background(), 701)
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `CREATE FUNCTION test_withdrawal_change_time() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.request_time_utc := '2020-01-01T00:00:00Z'; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `CREATE TRIGGER test_withdrawal_change_time BEFORE INSERT ON evidence_intents FOR EACH ROW EXECUTE FUNCTION test_withdrawal_change_time()`); err != nil {
		t.Fatal(err)
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, op); err == nil {
		t.Fatal("modified valid timestamp accepted")
	}
	var n int
	if err := r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM evidence_intents WHERE operation_id=$1`, op).Scan(&n); err != nil || n != 0 {
		t.Fatalf("modified timestamp persisted %d: %v", n, err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `DROP TRIGGER test_withdrawal_change_time ON evidence_intents`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, op); err != nil {
		t.Fatalf("retry after mismatch rollback: %v", err)
	}
}

func TestWithdrawalV2AdmissionRejectsLegacyAndBusy(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := identity.WithUser(context.Background(), 701)
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	legacy := withdrawalV2Payload{OwnerID: owner, LedgerID: ledger, OperationID: op, Kind: "withdrawal_requested", RequestedAt: "2020-01-01T00:00:00Z"}
	if err = r.prepareWithdrawalV2(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err = r.prepareWithdrawalV2Admission(ctx, 701, ledger, op); err == nil {
		t.Fatal("legacy timestamp adopted as boundary timestamp")
	}
	if _, err = r.db.DB.ExecContext(ctx, `DELETE FROM evidence_intents WHERE user_id=701 AND operation_id=$1`, op); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO ai_consent_inflight(id,user_id,version) VALUES($1,701,'v1')`, op); err != nil {
		t.Fatal(err)
	}
	if _, err = r.prepareWithdrawalV2Admission(ctx, 701, ledger, op); err == nil || !errors.Is(err, errEvidenceIntentUnknown) {
		t.Fatalf("busy user accepted: %v", err)
	}
	var n int
	if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM evidence_intents WHERE user_id=701`).Scan(&n); err != nil || n != 0 {
		t.Fatal("busy preparation persisted")
	}
}

func TestWithdrawalV2AdmissionCommitFailureRollsBack(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := identity.WithUser(context.Background(), 701)
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `CREATE FUNCTION test_withdrawal_commit_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected commit failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `CREATE CONSTRAINT TRIGGER test_withdrawal_commit_failure AFTER INSERT ON evidence_intents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION test_withdrawal_commit_failure()`); err != nil {
		t.Fatal(err)
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, op); err == nil {
		t.Fatal("failed commit treated as prepared")
	}
	var n int
	if err := r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM evidence_intents WHERE operation_id=$1`, op).Scan(&n); err != nil || n != 0 {
		t.Fatalf("failed commit persisted %d: %v", n, err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `DROP TRIGGER test_withdrawal_commit_failure ON evidence_intents`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, op); err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
}

func TestWithdrawalV2PreparationSourceMigration(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := identity.WithUser(context.Background(), 701)
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `DROP TABLE account_deletion_receipts; DROP TABLE account_deletion_binding; ALTER TABLE withdrawal_requests DROP COLUMN deletion_requested; DROP TRIGGER ai_consent_advance_generation ON ai_user_consents; DROP FUNCTION ai_consent_advance_generation(); DROP FUNCTION ai_consent_grant_generation(BIGINT,TEXT,BIGINT); DROP FUNCTION ai_consent_begin_withdrawal(BIGINT); DROP FUNCTION ai_consent_finish_withdrawal(BIGINT); ALTER TABLE ai_user_consents DROP COLUMN consent_generation; DROP TRIGGER protect_consent_external_intent ON evidence_intents; DROP TABLE consent_external_intents; DROP FUNCTION protect_consent_external_intent(); DROP TRIGGER protect_unwitnessed_consent_send ON ai_consent_inflight; DROP FUNCTION protect_unwitnessed_consent_send(); DROP TRIGGER protect_unwitnessed_consent_withdrawal ON ai_user_consents; DROP FUNCTION protect_unwitnessed_consent_withdrawal(); DROP FUNCTION consent_has_unverified_candidate(BIGINT); DROP FUNCTION consent_candidate_event_digest(TEXT,TEXT,TEXT,TEXT,TEXT,BIGINT); DROP TRIGGER protect_consent_withdrawal_candidate_intent ON evidence_intents; DROP TABLE consent_withdrawal_drains; DROP TABLE consent_withdrawal_candidates; DROP FUNCTION protect_consent_withdrawal_candidate_intent(); DROP TABLE restore_candidate_runs; DROP TABLE withdrawal_completion_attempts; DROP TABLE withdrawal_completion_candidates; DROP TABLE withdrawal_materialization_candidates; DROP TABLE withdrawal_admission_confirmations; DROP TABLE withdrawal_admission_attempts; DROP TABLE withdrawal_admission_candidates`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `DROP TRIGGER evidence_intent_reserve_operation ON evidence_intents; DROP TRIGGER evidence_intent_identity_immutable ON evidence_intents; DROP TABLE evidence_operation_namespace`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `DROP TABLE withdrawal_v2_cancellations`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE evidence_intents DROP COLUMN preparation_source`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version IN (25,26,27,28,29,30,31,32,33,34,35,36,37,38,39,40,41)`); err != nil {
		t.Fatal(err)
	}
	p := withdrawalV2Payload{OwnerID: owner, LedgerID: "0123456789abcdef0123456789abcdef", OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "withdrawal_requested", RequestedAt: "2020-01-01T00:00:00Z"}
	if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version,format_version,request_time_utc) VALUES (701,$1,$2,$3,$4,'',2,$5)`, p.OwnerID, p.LedgerID, p.OperationID, p.Kind, p.RequestedAt); err != nil {
		t.Fatal(err)
	}
	if err = Migrate(ctx, r.db.DB); err != nil {
		t.Fatal(err)
	}
	var source string
	if err = r.db.DB.QueryRowContext(ctx, `SELECT preparation_source FROM evidence_intents WHERE operation_id=$1`, p.OperationID).Scan(&source); err != nil || source != "legacy" {
		t.Fatalf("old record source %q: %v", source, err)
	}
	if err = r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = r.prepareWithdrawalV2Admission(ctx, 701, p.LedgerID, p.OperationID); err == nil {
		t.Fatal("migrated legacy timestamp accepted")
	}
}
