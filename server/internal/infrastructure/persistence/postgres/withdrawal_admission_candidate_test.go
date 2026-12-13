package postgres

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type candidateObservation struct {
	fail  bool
	calls *int
}

func (c candidateObservation) Valid(context.Context) error {
	if c.calls != nil {
		*c.calls++
	}
	if c.fail {
		return errors.New("unknown")
	}
	return nil
}
func (c candidateObservation) ConfirmWithdrawal(context.Context, restoreevidence.WithdrawalV2) error {
	if c.calls != nil {
		*c.calls++
	}
	if c.fail {
		return errors.New("unknown")
	}
	return nil
}

func TestWithdrawalAdmissionCandidate(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	a := identity.WithUser(ctx, 701)
	b := identity.WithUser(ctx, 702)
	ledger, op, confirm := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op)
	if err != nil {
		t.Fatal(err)
	}
	e := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: p.OwnerID, OperationID: op, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
	e.Digest = restoreevidence.WithdrawalV2Digest(e)
	if err := r.bindWithdrawalV2Attempt(a, p, e); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reserveWithdrawalAdmissionCandidate(a, p, e, confirm, candidateObservation{fail: true}); err == nil {
		t.Fatal("unknown authority accepted")
	}
	calls := 0
	if _, err := r.reserveWithdrawalAdmissionCandidate(b, p, e, confirm, candidateObservation{calls: &calls}); err == nil || calls != 0 {
		t.Fatal("other owner accepted")
	}
	unknown := p
	unknown.OperationID = "dddddddddddddddddddddddddddddddd"
	unknownAttempt := e
	unknownAttempt.OperationID = unknown.OperationID
	unknownAttempt.Digest = restoreevidence.WithdrawalV2Digest(unknownAttempt)
	if _, err := r.reserveWithdrawalAdmissionCandidate(a, unknown, unknownAttempt, confirm, candidateObservation{calls: &calls}); err == nil || calls != 0 {
		t.Fatal("unregistered operation disclosed")
	}
	if _, err := r.db.DB.ExecContext(ctx, `CREATE FUNCTION suppress_admission_candidate() RETURNS trigger AS $$ BEGIN RETURN NULL; END $$ LANGUAGE plpgsql; CREATE TRIGGER suppress_candidate BEFORE INSERT ON withdrawal_admission_candidates FOR EACH ROW EXECUTE FUNCTION suppress_admission_candidate()`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reserveWithdrawalAdmissionCandidate(a, p, e, confirm, candidateObservation{}); err == nil {
		t.Fatal("suppressed insert accepted")
	}
	if _, err := r.db.DB.ExecContext(ctx, `DROP TRIGGER suppress_candidate ON withdrawal_admission_candidates; DROP FUNCTION suppress_admission_candidate()`); err != nil {
		t.Fatal(err)
	}
	first, err := r.reserveWithdrawalAdmissionCandidate(a, p, e, confirm, candidateObservation{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := r.reserveWithdrawalAdmissionCandidate(a, p, e, confirm, candidateObservation{})
	if err != nil || !first.Equal(again) {
		t.Fatalf("retry changed timestamp: %v", err)
	}
	if _, err := r.reserveWithdrawalAdmissionCandidate(a, p, e, "cccccccccccccccccccccccccccccccc", candidateObservation{}); err == nil {
		t.Fatal("different operation accepted")
	}
	if _, err := r.db.DB.ExecContext(ctx, `UPDATE withdrawal_admission_candidates SET logical_at=logical_at + interval '1 second' WHERE user_id=701`); err == nil {
		t.Fatal("candidate mutated")
	}
	if _, err := r.db.DB.ExecContext(ctx, `DELETE FROM withdrawal_admission_candidates WHERE user_id=701`); err == nil {
		t.Fatal("candidate deleted")
	}
	var count int
	if err := r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM withdrawal_requests WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("candidate accepted request: %d %v", count, err)
	}
	child := withdrawalV2Payload{OwnerID: p.OwnerID, LedgerID: p.LedgerID, OperationID: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", Kind: "withdrawal_completed", RequestedAt: p.RequestedAt, RequestOperationID: p.OperationID}
	if err := r.prepareWithdrawalV2(a, child); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reserveWithdrawalAdmissionCandidate(a, p, e, confirm, candidateObservation{}); err == nil {
		t.Fatal("completion candidate accepted before admission")
	}
}

func TestWithdrawalAdmissionOperationRace(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	a, b := identity.WithUser(ctx, 701), identity.WithUser(ctx, 702)
	ledger, op, confirm := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op)
	if err != nil {
		t.Fatal(err)
	}
	e := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: p.OwnerID, OperationID: op, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
	e.Digest = restoreevidence.WithdrawalV2Digest(e)
	if err := r.bindWithdrawalV2Attempt(a, p, e); err != nil {
		t.Fatal(err)
	}
	other, err := r.activeEvidenceOwner(b)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		_, err := r.reserveWithdrawalAdmissionCandidate(a, p, e, confirm, candidateObservation{})
		results <- err
	}()
	go func() {
		<-start
		_, err := r.db.DB.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version) VALUES(702,$1,$2,$3,'consent_granted','v1')`, other, ledger, confirm)
		results <- err
	}()
	close(start)
	x, y := <-results, <-results
	if (x == nil) == (y == nil) {
		t.Fatalf("exactly one writer must succeed: %v / %v", x, y)
	}
	var count int
	if err := r.db.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM evidence_intents WHERE operation_id=$1)+(SELECT count(*) FROM withdrawal_admission_candidates WHERE confirmation_operation_id=$1)`, confirm).Scan(&count); err != nil || count != 1 {
		t.Fatalf("operation appears %d times: %v", count, err)
	}
}

func TestWithdrawalNamespaceMigrationWaitsForOldWriter(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	for _, q := range []string{`DROP TABLE account_deletion_receipts; DROP TABLE account_deletion_binding; ALTER TABLE withdrawal_requests DROP COLUMN deletion_requested; DROP TRIGGER ai_consent_advance_generation ON ai_user_consents; DROP FUNCTION ai_consent_advance_generation(); DROP FUNCTION ai_consent_grant_generation(BIGINT,TEXT,BIGINT); DROP FUNCTION ai_consent_begin_withdrawal(BIGINT); DROP FUNCTION ai_consent_finish_withdrawal(BIGINT); ALTER TABLE ai_user_consents DROP COLUMN consent_generation; DROP TRIGGER protect_consent_external_intent ON evidence_intents`, `DROP TABLE consent_external_intents`, `DROP FUNCTION protect_consent_external_intent()`, `DROP TRIGGER protect_unwitnessed_consent_send ON ai_consent_inflight`, `DROP FUNCTION protect_unwitnessed_consent_send()`, `DROP TRIGGER protect_unwitnessed_consent_withdrawal ON ai_user_consents`, `DROP FUNCTION protect_unwitnessed_consent_withdrawal()`, `DROP FUNCTION consent_has_unverified_candidate(BIGINT)`, `DROP FUNCTION consent_candidate_event_digest(TEXT,TEXT,TEXT,TEXT,TEXT,BIGINT)`, `DROP TRIGGER protect_consent_withdrawal_candidate_intent ON evidence_intents`, `DROP TABLE consent_withdrawal_drains`, `DROP TABLE consent_withdrawal_candidates`, `DROP FUNCTION protect_consent_withdrawal_candidate_intent()`, `DROP TABLE restore_candidate_runs`, `DROP TABLE withdrawal_completion_attempts`, `DROP TABLE withdrawal_completion_candidates`, `DROP TABLE withdrawal_materialization_candidates`, `DROP TABLE withdrawal_admission_confirmations`, `DROP TABLE withdrawal_admission_attempts`, `DROP TABLE withdrawal_admission_candidates`, `DROP TRIGGER evidence_intent_reserve_operation ON evidence_intents`, `DROP TRIGGER evidence_intent_identity_immutable ON evidence_intents`, `DROP TABLE evidence_operation_namespace`, `DELETE FROM schema_migrations WHERE version IN (27,28,29,30,31,32,33,34,35,36,37,38,39,40,41)`} {
		if _, err := r.db.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := r.activeEvidenceOwner(identity.WithUser(ctx, 702))
	if err != nil {
		t.Fatal(err)
	}
	op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	old, err := r.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback()
	if _, err = old.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version) VALUES(702,$1,'0123456789abcdef0123456789abcdef',$2,'consent_granted','v1')`, owner, op); err != nil {
		t.Fatal(err)
	}
	var schema string
	if err = r.db.DB.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(os.Getenv("ARRAN_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	q := dsn.Query()
	q.Set("search_path", schema)
	q.Set("default_transaction_isolation", "repeatable read")
	dsn.RawQuery = q.Encode()
	migrationDB, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer migrationDB.Close()
	var defaultIsolation string
	if err = migrationDB.QueryRowContext(ctx, `SHOW default_transaction_isolation`).Scan(&defaultIsolation); err != nil || defaultIsolation != "repeatable read" {
		t.Fatalf("default isolation %q: %v", defaultIsolation, err)
	}
	result := make(chan error, 1)
	go func() { result <- Migrate(ctx, migrationDB) }()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		var waiting bool
		if err = r.db.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE relation=to_regclass('evidence_intents') AND mode='ShareRowExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("migration exited before lock waited: %v", err)
		case <-deadline.C:
			t.Fatal("migration did not request the relation lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err = old.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = <-result; err != nil {
		t.Fatal(err)
	}
	var source string
	if err = r.db.DB.QueryRowContext(ctx, `SELECT source FROM evidence_operation_namespace WHERE operation_id=$1`, op).Scan(&source); err != nil || source != "intent" {
		t.Fatalf("old writer missing from namespace: %q %v", source, err)
	}
	request := "cccccccccccccccccccccccccccccccc"
	if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version) VALUES(702,$1,'0123456789abcdef0123456789abcdef',$2,'withdrawal_requested','')`, owner, request); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO withdrawal_admission_candidates(user_id,request_operation_id,confirmation_operation_id,owner_id,ledger_id,attempt_generation,attempt_digest,logical_at) VALUES(702,$1,$2,$3,'0123456789abcdef0123456789abcdef',1,repeat('a',64),clock_timestamp())`, request, op, owner); err == nil {
		t.Fatal("collision with old writer accepted")
	}
}

func TestWithdrawalAdmissionCandidateRejectsClockReversal(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	userCtx := identity.WithUser(ctx, 701)
	ledger, op, confirm := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(userCtx, 701, ledger, op)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a preparation written by a database clock ahead of this one.
	var future time.Time
	if err = r.db.DB.QueryRowContext(ctx, `SELECT clock_timestamp() + interval '3 seconds'`).Scan(&future); err != nil {
		t.Fatal(err)
	}
	p.RequestedAt = future.UTC().Format(time.RFC3339Nano)
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE evidence_intents SET request_time_utc=$1 WHERE user_id=701 AND operation_id=$2`, p.RequestedAt, op); err != nil {
		t.Fatal(err)
	}
	e := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: p.OwnerID, OperationID: op, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
	e.Digest = restoreevidence.WithdrawalV2Digest(e)
	if err = r.bindWithdrawalV2Attempt(userCtx, p, e); err != nil {
		t.Fatal(err)
	}
	if _, err = r.reserveWithdrawalAdmissionCandidate(userCtx, p, e, confirm, candidateObservation{}); err == nil {
		t.Fatal("backwards time reserved")
	}
	var count int
	if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM withdrawal_admission_candidates WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatal("backwards time left candidate")
	}
	// Wait on the DB clock rather than assuming wall-clock scheduling.
	deadline := time.Now().Add(8 * time.Second)
	for {
		var now time.Time
		if err = r.db.DB.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		if !now.Before(future) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("clock did not catch up")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err = r.reserveWithdrawalAdmissionCandidate(userCtx, p, e, confirm, candidateObservation{}); err != nil {
		t.Fatalf("retry after clock recovery: %v", err)
	}
}
