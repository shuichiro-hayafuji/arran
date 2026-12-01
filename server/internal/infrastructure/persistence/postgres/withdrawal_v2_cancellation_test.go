package postgres

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

func TestWithdrawalV2CancellationFencesAttempt(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	for _, bindFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel_first", true: "bind_first"}[bindFirst], func(t *testing.T) {
			r := openReconciliationRepository(t)
			ctx := context.Background()
			a := identity.WithUser(ctx, 701)
			b := identity.WithUser(ctx, 702)
			now := time.Now()
			if err := r.SaveImportPreview(a, "cancel-receipt", previewItems(t, "cancel-receipt"), now, now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			receipt, err := r.CommitImportPreview(a, "cancel-receipt", now)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
				t.Fatal(err)
			}
			p, err := r.prepareWithdrawalV2Admission(a, 701, "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
			if err != nil {
				t.Fatal(err)
			}
			e := restoreevidence.WithdrawalV2{Version: 2, OwnerID: p.OwnerID, LedgerID: p.LedgerID, OperationID: p.OperationID, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
			e.Digest = restoreevidence.WithdrawalV2Digest(e)
			if err = r.cancelUnboundWithdrawalV2(b, p); err == nil {
				t.Fatal("other owner cancelled")
			}
			if bindFirst {
				if err = r.bindWithdrawalV2Attempt(a, p, e); err != nil {
					t.Fatal(err)
				}
				if err = r.cancelUnboundWithdrawalV2(a, p); err == nil {
					t.Fatal("bound attempt cancelled")
				}
				return
			}
			if err = r.cancelUnboundWithdrawalV2(a, p); err != nil {
				t.Fatal(err)
			}
			if err = r.cancelUnboundWithdrawalV2(a, p); err != nil {
				t.Fatalf("retry after unknown result: %v", err)
			}
			got, err := r.CommitImportPreview(a, "cancel-receipt", now)
			if err != nil || got != receipt {
				t.Fatalf("receipt changed: %#v %v", got, err)
			}
			if err = r.bindWithdrawalV2Attempt(a, p, e); err == nil {
				t.Fatal("cancelled intent bound")
			}
			if _, err = (withdrawalV2Journal{r}).LoadWithdrawal(a, p.OwnerID, p.OperationID); err == nil {
				t.Fatal("cancelled journal loaded")
			}
			if _, err = r.prepareWithdrawalV2Admission(a, 701, p.LedgerID, p.OperationID); err == nil {
				t.Fatal("cancelled ID reused")
			}
			var intents, cancellations, requests int
			if err = r.db.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM evidence_intents WHERE user_id=701), (SELECT count(*) FROM withdrawal_v2_cancellations WHERE user_id=701), (SELECT count(*) FROM withdrawal_requests WHERE user_id=701)`).Scan(&intents, &cancellations, &requests); err != nil || intents != 1 || cancellations != 1 || requests != 0 {
				t.Fatalf("records %d %d %d %v", intents, cancellations, requests, err)
			}
		})
	}
}

func TestWithdrawalV2CancellationConcurrentBind(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	a := identity.WithUser(ctx, 701)
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(a, 701, "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	e := restoreevidence.WithdrawalV2{Version: 2, OwnerID: p.OwnerID, LedgerID: p.LedgerID, OperationID: p.OperationID, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
	e.Digest = restoreevidence.WithdrawalV2Digest(e)
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() { <-start; results <- r.cancelUnboundWithdrawalV2(a, p) }()
	go func() { <-start; results <- r.bindWithdrawalV2Attempt(a, p, e) }()
	close(start)
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("exactly one must succeed: %v / %v", first, second)
	}
}

func TestWithdrawalV2CancellationContradictionsFailClosed(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	for _, kind := range []string{"legacy", "bound", "child", "request"} {
		t.Run(kind, func(t *testing.T) {
			r := openReconciliationRepository(t)
			ctx := context.Background()
			a := identity.WithUser(ctx, 701)
			if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
				t.Fatal(err)
			}
			p, err := r.prepareWithdrawalV2Admission(a, 701, "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "legacy":
				_, err = r.db.DB.ExecContext(ctx, `UPDATE evidence_intents SET preparation_source='legacy' WHERE user_id=701`)
			case "bound":
				e := restoreevidence.WithdrawalV2{Version: 2, OwnerID: p.OwnerID, LedgerID: p.LedgerID, OperationID: p.OperationID, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
				e.Digest = restoreevidence.WithdrawalV2Digest(e)
				err = r.bindWithdrawalV2Attempt(a, p, e)
			case "child":
				_, err = r.db.DB.ExecContext(ctx, `INSERT INTO evidence_intents(user_id,owner_id,ledger_id,operation_id,kind,policy_version,format_version,request_time_utc,request_operation_id) VALUES(701,$1,$2,'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','withdrawal_completed','',2,$3,$4)`, p.OwnerID, p.LedgerID, p.RequestedAt, p.OperationID)
			case "request":
				_, err = r.db.DB.ExecContext(ctx, `INSERT INTO withdrawal_requests(user_id) VALUES(701)`)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO withdrawal_v2_cancellations(user_id,operation_id) VALUES(701,$1)`, p.OperationID); err != nil {
				t.Fatal(err)
			}
			tx, err := r.db.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			preparing, err := withdrawalPreparationExists(ctx, tx, 701)
			tx.Rollback()
			if err != nil || !preparing {
				t.Fatalf("%s cleared gate: %v %v", kind, preparing, err)
			}
			if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO consultations(id,user_id,created_at,user_message,inferred_category,ai_recommendation,ai_reasoning_summary,current_situation,alternative,final_question,budget_snapshot_json,status,response_source) VALUES(9701,701,'2026-01-01','','','','','','','','{}','answered','test')`); err != nil {
				t.Fatal(err)
			}
			if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO chat_purchase_schedule(user_id,purchase_id,consultation_id,due_at,first_sent) VALUES(701,'due-701',9701,'2026-01-01',false)`); err != nil {
				t.Fatal(err)
			}
			ids, err := r.DuePurchaseOwners(ctx, time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				if id == 701 {
					t.Fatal("contradictory cancellation selected notification")
				}
			}
		})
	}
}

func TestWithdrawalV2CancellationSuppressedInsert(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	a := identity.WithUser(ctx, 701)
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(a, 701, "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `CREATE FUNCTION suppress_cancel() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$; CREATE TRIGGER suppress_cancel BEFORE INSERT ON withdrawal_v2_cancellations FOR EACH ROW EXECUTE FUNCTION suppress_cancel()`); err != nil {
		t.Fatal(err)
	}
	if err = r.cancelUnboundWithdrawalV2(a, p); err == nil {
		t.Fatal("suppressed insert reported success")
	}
	var n int
	if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM withdrawal_v2_cancellations`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("unexpected cancellation %d: %v", n, err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `DROP TRIGGER suppress_cancel ON withdrawal_v2_cancellations`); err != nil {
		t.Fatal(err)
	}
	if err = r.cancelUnboundWithdrawalV2(a, p); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO withdrawal_requests(user_id) VALUES(701)`); err != nil {
		t.Fatal(err)
	}
	if err = r.cancelUnboundWithdrawalV2(a, p); err != nil {
		t.Fatalf("historical retry after later request: %v", err)
	}
	tx, err := r.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	preparing, err := withdrawalPreparationExists(ctx, tx, 701)
	tx.Rollback()
	if err != nil || !preparing {
		t.Fatal("historical retry cleared inconsistent gate")
	}
}
