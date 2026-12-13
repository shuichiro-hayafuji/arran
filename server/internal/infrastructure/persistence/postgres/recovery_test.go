package postgres

import (
	"context"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
	"os"
	"strings"
	"testing"
)

func TestIsolatedRecovery(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	ctx := context.Background()
	r := openReconciliationSchema(t, Migrate)
	exec := func(query string) {
		t.Helper()
		if _, err := r.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users(id,username,password_hash) VALUES(701,'test701','disabled'),(702,'test702','disabled');
 INSERT INTO auth_sessions(token_hash,user_id,password_hash,expires_at) VALUES('a',701,'disabled',now()+interval '1 day'),('b',702,'disabled',now()+interval '1 day');
 UPDATE ai_consent_policy SET version='v1',description='policy';
 INSERT INTO ai_user_consents(user_id,granted_version) VALUES(701,'v1');
 UPDATE withdrawal_batch_health SET checked_at=now()`)
	id := func(s string) string { return strings.Repeat(s, 32) }
	m := restoreevidence.RecoveryManifest{RunID: id("1"), CandidateID: id("2"), DeletionLedgerID: strings.Repeat("a", 32), DeletionHead: strings.Repeat("b", 64), Database: "arran_restore_new", DatabaseOID: 123, Account: "123456789012", Table: "trial", TableID: "fixed", PrincipalARN: "role", Head: restoreevidence.Head{LedgerID: id("3"), Generation: 2, Digest: id("4") + id("5")}}
	for _, uid := range []int64{701, 702} {
		o := restoreevidence.RecoveryOwner{UserID: uid, Status: "active"}
		if err := r.db.QueryRow("SELECT evidence_owner_id FROM users WHERE id=$1", uid).Scan(&o.OwnerID); err != nil {
			t.Fatal(err)
		}
		m.Owners = append(m.Owners, o)
	}
	m.ConsentOwners = []string{m.Owners[0].OwnerID}
	attempt := func(plan restoreevidence.RecoveryManifest, want bool) {
		t.Helper()
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		err = applyRecoveryTx(ctx, tx, plan)
		if (err == nil) != want {
			t.Fatalf("wanted success %v, got %v", want, err)
		}
		if want {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	}
	exec("UPDATE users SET is_active=false WHERE id=702")
	attempt(m, false)
	exec("UPDATE users SET is_active=true WHERE id=702")
	exec(`INSERT INTO consultations(user_id,created_at,user_message,inferred_category,ai_recommendation,ai_reasoning_summary,current_situation,alternative,final_question,budget_snapshot_json,status,response_source) VALUES(702,'2026','preserve','','','','','','','{}','ok','test');
 INSERT INTO transactions(user_id,transaction_date,description,normalized_merchant,amount,transaction_type,category,source,source_account_name,fingerprint,imported_at,raw_data_json) VALUES(702,'2026-01-01','preserve','test',123,'expense','test','test','test','unique','2026','{}')`)
	m.Owners[1].RequestedAt = "2025-03-01T14:59:59Z"
	m.Owners[1].Status = "deletion_pending"
	m.Owners[1].CompletedAt = ""
	attempt(m, false)
	exec("INSERT INTO withdrawal_requests(user_id,requested_at,deletion_requested) VALUES(702,'2025-03-01T14:59:59Z',true)")
	m.Owners[1].Status = "legacy_pending"
	attempt(m, false)
	exec("DELETE FROM withdrawal_requests")
	m.Owners[1].Status = "legacy_completed"
	m.Owners[1].CompletedAt = "2025-03-01T15:00:00Z"
	incomplete := m
	incomplete.Owners = incomplete.Owners[:1]
	attempt(incomplete, false)
	m.Owners[0].UserID, m.Owners[1].UserID = 702, 701
	attempt(m, false)
	m.Owners[0].UserID, m.Owners[1].UserID = 701, 702
	exec("INSERT INTO ai_consent_inflight(id,user_id,version) VALUES('unknown',701,'v1')")
	attempt(m, false)
	exec("DELETE FROM ai_consent_inflight")
	exec("INSERT INTO users(id,username,password_hash) VALUES(703,'test703','disabled'); INSERT INTO withdrawal_requests(user_id,requested_at,deletion_requested) VALUES(703,'2025-03-01T14:59:59Z',true)")
	queued := restoreevidence.RecoveryOwner{UserID: 703, Status: "deletion_pending", RequestedAt: "2025-03-01T14:59:59Z"}
	if err := r.db.QueryRow("SELECT evidence_owner_id FROM users WHERE id=703").Scan(&queued.OwnerID); err != nil {
		t.Fatal(err)
	}
	m.Owners = append(m.Owners, queued)
	m.Head.Generation = 3
	exec(`CREATE FUNCTION revive_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO auth_sessions VALUES('ghost',701,'disabled',now()); RETURN NEW; END; $$;
 CREATE TRIGGER revive AFTER INSERT ON restore_candidate_runs FOR EACH ROW EXECUTE FUNCTION revive_session()`)
	attempt(m, false)
	exec("DROP TRIGGER revive ON restore_candidate_runs")
	var ok bool
	if err := r.db.QueryRow("SELECT count(*)=2 AND NOT EXISTS(SELECT 1 FROM restore_candidate_runs) FROM auth_sessions").Scan(&ok); err != nil || !ok {
		t.Fatal("partial mutation", err)
	}
	attempt(m, true)
	attempt(m, true)
	m.RunID = id("9")
	attempt(m, false)
	if err := r.db.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM auth_sessions) AND EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=703 AND deletion_requested AND completed_at IS NULL) AND count(*)=3 AND bool_and(consent_generation=2 AND granted_version IS NULL AND NOT withdrawal_pending) FROM ai_user_consents`).Scan(&ok); err != nil || !ok {
		t.Fatal("unsafe restore", err)
	}
	if err := r.db.QueryRow(`SELECT NOT is_active AND EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=702 AND completed_at='2025-03-01T15:00:00Z')
 AND EXISTS(SELECT 1 FROM consultations WHERE user_id=702 AND user_message='preserve')
 AND EXISTS(SELECT 1 FROM transactions WHERE user_id=702 AND amount=123 AND description='preserve')
 FROM users WHERE id=702`).Scan(&ok); err != nil || !ok {
		t.Fatal("retirement or history mismatch", err)
	}
	owner := identity.WithUser(ctx, 701)
	if r.GrantConsentAtGeneration(owner, 701, "v1", 0) == nil {
		t.Fatal("backup generation accepted")
	}
	if err := r.GrantConsentAtGeneration(owner, 701, "v1", 2); err != nil {
		t.Fatal(err)
	}
}
