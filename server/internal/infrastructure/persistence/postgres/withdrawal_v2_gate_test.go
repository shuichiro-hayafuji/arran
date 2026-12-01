package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/consultation"
	"github.com/shuichirohayafuji/spendable-today/server/internal/domain"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

func TestWithdrawalV2PreparedGate(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a, b := identity.WithUser(ctx, 701), identity.WithUser(ctx, 702)
	if _, err := r.db.DB.ExecContext(ctx, `UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if err := r.GrantConsent(a, 701, "v1"); err != nil {
		t.Fatal(err)
	}
	if err := r.GrantConsent(b, 702, "v1"); err != nil {
		t.Fatal(err)
	}
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, id := range []string{"prepared-saved", "prepared-unsaved"} {
		if err := r.SaveImportPreview(a, id, previewItems(t, id), now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	saved, err := r.CommitImportPreview(a, "prepared-saved", now)
	if err != nil {
		t.Fatal(err)
	}
	receipt := consultation.RequestReceipt{ID: "prepared-existing", PayloadHash: "hash", Month: "2026-11", ExpiresAt: now.Add(time.Hour)}
	stored, claimed, err := r.ClaimChatRequest(a, receipt)
	if err != nil || !claimed {
		t.Fatalf("initial claim %v %v", claimed, err)
	}
	state, err := r.LoadChatState(a)
	if err != nil {
		t.Fatal(err)
	}
	thread := consultation.Thread{CreatedAt: now.UTC().Format(time.RFC3339), Messages: []consultation.Message{{Role: "user", Content: "completed before preparation"}}, Reply: consultation.Reply{Status: "answered", Answer: "result"}}
	if _, err = r.SaveChatTurn(consultation.WithRequestReference(a, consultation.RequestReference{ID: stored.ID, Deadline: stored.ExpiresAt}), state, thread); err != nil {
		t.Fatal(err)
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op); err != nil {
		t.Fatal(err)
	}
	// No acceptance is reported solely because the internal row exists.
	requested, err := r.WithdrawalRequested(a, 701)
	if err != nil || requested {
		t.Fatalf("preparation accepted: %v %v", requested, err)
	}
	if err := r.RequestWithdrawal(a, 701); !errors.Is(err, identity.ErrWithdrawalPreparing) {
		t.Fatalf("legacy acceptance: %v", err)
	}
	var requests int
	if err := r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM withdrawal_requests WHERE user_id=701`).Scan(&requests); err != nil || requests != 0 {
		t.Fatalf("unexpected request count %d: %v", requests, err)
	}
	called := false
	if err := r.WithConsent(a, 701, "v1", func(context.Context) error { called = true; return nil }); !errors.Is(err, identity.ErrWithdrawalPreparing) || called {
		t.Fatalf("external send: called=%v err=%v", called, err)
	}
	if err := r.GrantConsent(a, 701, "v1"); !errors.Is(err, identity.ErrWithdrawalPreparing) {
		t.Fatalf("grant: %v", err)
	}
	if _, err := r.ReserveSyncConsultation(a, "blocked-reservation", "2026-11"); !errors.Is(err, identity.ErrWithdrawalPreparing) {
		t.Fatalf("reservation: %v", err)
	}
	newReceipt := receipt
	newReceipt.ID = "prepared-new"
	if _, claimed, err := r.ClaimChatRequest(a, newReceipt); !errors.Is(err, identity.ErrWithdrawalPreparing) || claimed {
		t.Fatalf("new claim: %v %v", claimed, err)
	}
	if got, claimed, err := r.ClaimChatRequest(a, receipt); err != nil || claimed || got.Status != "completed" || got.Result == nil {
		t.Fatalf("existing receipt: %+v %v %v", got, claimed, err)
	}
	if got, err := r.CommitImportPreview(a, "prepared-saved", now); err != nil || got != saved {
		t.Fatalf("committed CSV receipt: %+v %v", got, err)
	}
	if _, err := r.CommitImportPreview(a, "prepared-unsaved", now); !errors.Is(err, identity.ErrWithdrawalPreparing) {
		t.Fatalf("new CSV commit: %v", err)
	}
	if _, err := r.CommitImportPreview(b, "prepared-saved", now); err == nil {
		t.Fatal("other owner accessed receipt")
	}
	if err := r.WithConsent(b, 702, "v1", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("other owner blocked: %v", err)
	}
	// Revocation remains available even though new consent and sends are gated.
	if err := r.WithdrawConsent(a, 701); err != nil {
		t.Fatalf("consent revocation blocked: %v", err)
	}
	status, err := r.ConsentStatus(a, 701, "v1")
	if err != nil || status.Granted {
		t.Fatalf("consent remained granted: %+v %v", status, err)
	}
}

func TestWithdrawalV2PreparationSendRace(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a := identity.WithUser(ctx, 701)
	if _, err := r.db.DB.ExecContext(ctx, `UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if err := r.GrantConsent(a, 701, "v1"); err != nil {
		t.Fatal(err)
	}
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	done := make(chan error, 1)
	go func() {
		done <- r.WithConsent(a, 701, "v1", func(context.Context) error { close(entered); <-release; return nil })
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("send never started")
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op); err == nil {
		t.Fatal("inflight send allowed preparation")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("send completion timed out")
	}
	if _, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op); err != nil {
		t.Fatalf("preparation after completion: %v", err)
	}
	called := false
	if err := r.WithConsent(a, 701, "v1", func(context.Context) error { called = true; return nil }); !errors.Is(err, identity.ErrWithdrawalPreparing) || called {
		t.Fatalf("send after preparation: %v %v", called, err)
	}
}

func TestWithdrawalV2PreparationOwnerLockRace(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a, b := identity.WithUser(ctx, 701), identity.WithUser(ctx, 702)
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// A send admission holding the owner lock commits its in-flight marker
	// before preparation can examine work. The waiter must see it and fail.
	send, err := r.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer send.Rollback()
	if _, err = send.ExecContext(ctx, `SELECT id FROM users WHERE id=701 FOR NO KEY UPDATE`); err != nil {
		t.Fatal(err)
	}
	if _, err = send.ExecContext(ctx, `INSERT INTO ai_consent_inflight(id,user_id,version) VALUES('locking-send',701,'v1')`); err != nil {
		t.Fatal(err)
	}
	prepared := make(chan error, 1)
	go func() { _, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op); prepared <- err }()
	select {
	case err := <-prepared:
		t.Fatalf("preparation bypassed send lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err = send.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-prepared:
		if err == nil {
			t.Fatal("inflight marker missed")
		}
	case <-ctx.Done():
		t.Fatal("preparation remained blocked")
	}
	if _, err = r.db.DB.ExecContext(ctx, `DELETE FROM ai_consent_inflight WHERE id='locking-send'`); err != nil {
		t.Fatal(err)
	}
	// Conversely, work waiting on an owner's preparing transaction must see
	// its prepared row after commit rather than use a stale pre-lock snapshot.
	prep, err := r.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer prep.Rollback()
	var owner string
	if err = prep.QueryRowContext(ctx, `SELECT evidence_owner_id FROM users WHERE id=701 FOR NO KEY UPDATE`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err = prep.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version,format_version,request_time_utc,preparation_source) VALUES(701,$1,$2,$3,'withdrawal_requested','',2,'2026-11-29T00:00:00Z','db_boundary')`, owner, ledger, op); err != nil {
		t.Fatal(err)
	}
	admission := make(chan error, 1)
	go func() { admission <- r.BeginSyncContinuation(a, "waiting-continuation") }()
	select {
	case err := <-admission:
		t.Fatalf("work bypassed preparation lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err = r.BeginSyncContinuation(b, "other-owner-continuation"); err != nil {
		t.Fatalf("other owner blocked: %v", err)
	}
	if err = prep.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-admission:
		if !errors.Is(err, identity.ErrWithdrawalPreparing) {
			t.Fatalf("stale owner state: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("work remained blocked")
	}
	var count int
	if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM sync_consultation_reservations WHERE id='waiting-continuation'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("blocked work persisted %d: %v", count, err)
	}
}

func TestWithdrawalV2ReminderOwnersDoNotStarve(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	// One hundred prepared owners sort before the sole eligible owner.
	if _, err := r.db.DB.ExecContext(ctx, `UPDATE service_settings SET integer_value=1000 WHERE key='free_user_limit'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `INSERT INTO users(id,username,password_hash) SELECT n,'reminder-'||n,'x' FROM generate_series(10000,10100) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `INSERT INTO consultations(id,user_id,created_at,user_message,inferred_category,ai_recommendation,ai_reasoning_summary,current_situation,alternative,final_question,budget_snapshot_json,status,response_source) SELECT n,n,'2026-01-01','','','','','','','','{}','answered','test' FROM generate_series(10000,10100) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `INSERT INTO chat_purchase_schedule(user_id,purchase_id,consultation_id,due_at,first_sent) SELECT n,'due-'||n,n,'2026-01-01T00:00:00Z',FALSE FROM generate_series(10000,10100) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version,format_version,request_time_utc,preparation_source) SELECT id,evidence_owner_id,'0123456789abcdef0123456789abcdef',lpad(to_hex(id),32,'0'),'withdrawal_requested','',2,'2026-11-29T00:00:00Z','db_boundary' FROM users WHERE id BETWEEN 10000 AND 10099`); err != nil {
		t.Fatal(err)
	}
	ids, err := r.DuePurchaseOwners(ctx, time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
	if err != nil || len(ids) != 1 || ids[0] != 10100 {
		t.Fatalf("eligible owner starved: %v %v", ids, err)
	}
	// Selection is not the fence: preparation can commit before delivery.
	if _, err := r.db.DB.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version,format_version,request_time_utc,preparation_source) SELECT id,evidence_owner_id,'0123456789abcdef0123456789abcdef',lpad(to_hex(id),32,'0'),'withdrawal_requested','',2,'2026-11-29T00:00:00Z','db_boundary' FROM users WHERE id=10100`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveChatTurn(identity.WithUser(ctx, 10100), consultation.State{}, consultation.Thread{}); !errors.Is(err, identity.ErrWithdrawalPreparing) {
		t.Fatalf("delivery bypassed last-moment gate: %v", err)
	}
}

func TestWithdrawalV2PreparedPreviewCleanup(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	for _, mode := range []string{"save", "commit"} {
		t.Run(mode, func(t *testing.T) {
			r := openReconciliationRepository(t)
			ctx := context.Background()
			a, b := identity.WithUser(ctx, 701), identity.WithUser(ctx, 702)
			now := time.Now()
			old := now.Add(-2 * time.Hour)
			expired := now.Add(-time.Hour)
			future := now.Add(time.Hour)
			for _, x := range []struct {
				who    context.Context
				id     string
				empty  bool
				expiry time.Time
			}{
				{a, "expired", false, expired}, {a, "future", false, future}, {a, "empty-receipt", true, expired}, {a, "batch-receipt", false, expired}, {b, "other-expired", false, expired},
			} {
				var items []domain.Transaction
				if !x.empty {
					items = previewItems(t, x.id)
				}
				if err := r.SaveImportPreview(x.who, x.id, items, old, x.expiry); err != nil {
					t.Fatal(err)
				}
			}
			empty, err := r.CommitImportPreview(a, "empty-receipt", old)
			if err != nil {
				t.Fatal(err)
			}
			batch, err := r.CommitImportPreview(a, "batch-receipt", old)
			if err != nil {
				t.Fatal(err)
			}
			// A stale raw row is removed even if its batch receipt exists.
			if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO csv_import_previews(user_id,id,payload,expires_at) VALUES(701,'batch-receipt','stale',$1)`, expired.UnixNano()); err != nil {
				t.Fatal(err)
			}
			if err = r.RefreshWithdrawalBatchHealth(ctx); err != nil {
				t.Fatal(err)
			}
			ledger, op := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			if _, err = r.prepareWithdrawalV2Admission(a, 701, ledger, op); err != nil {
				t.Fatal(err)
			}
			if mode == "save" {
				err = r.SaveImportPreview(a, "must-not-save", nil, now, future)
			} else {
				_, err = r.CommitImportPreview(a, "expired", now)
			}
			if !errors.Is(err, identity.ErrWithdrawalPreparing) {
				t.Fatalf("new work not held: %v", err)
			}
			for _, x := range []struct {
				owner int
				id    string
				count int
			}{{701, "expired", 0}, {701, "future", 1}, {701, "empty-receipt", 1}, {701, "batch-receipt", 0}, {701, "must-not-save", 0}, {702, "other-expired", 1}} {
				var count int
				if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM csv_import_previews WHERE user_id=$1 AND id=$2`, x.owner, x.id).Scan(&count); err != nil || count != x.count {
					t.Fatalf("preview %d/%s: %d %v", x.owner, x.id, count, err)
				}
			}
			if got, err := r.CommitImportPreview(a, "empty-receipt", now); err != nil || got != empty {
				t.Fatalf("empty receipt lost: %+v %v", got, err)
			}
			if got, err := r.CommitImportPreview(a, "batch-receipt", now); err != nil || got != batch {
				t.Fatalf("batch receipt lost: %+v %v", got, err)
			}
		})
	}
}
