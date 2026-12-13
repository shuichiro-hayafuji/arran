package postgres

import (
	"context"
	"os"
	"testing"
)

func TestEvidenceOwnerMigration(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	// Reconstruct the immediately preceding version with existing owners.
	for _, q := range []string{`DROP TABLE account_deletion_receipts; DROP TABLE account_deletion_binding; ALTER TABLE withdrawal_requests DROP COLUMN deletion_requested; DROP TRIGGER ai_consent_advance_generation ON ai_user_consents; DROP FUNCTION ai_consent_advance_generation(); DROP FUNCTION ai_consent_grant_generation(BIGINT,TEXT,BIGINT); DROP FUNCTION ai_consent_begin_withdrawal(BIGINT); DROP FUNCTION ai_consent_finish_withdrawal(BIGINT); ALTER TABLE ai_user_consents DROP COLUMN consent_generation; DROP TRIGGER protect_consent_external_intent ON evidence_intents`, `DROP TABLE consent_external_intents`, `DROP FUNCTION protect_consent_external_intent()`, `DROP TRIGGER protect_unwitnessed_consent_send ON ai_consent_inflight`, `DROP FUNCTION protect_unwitnessed_consent_send()`, `DROP TRIGGER protect_unwitnessed_consent_withdrawal ON ai_user_consents`, `DROP FUNCTION protect_unwitnessed_consent_withdrawal()`, `DROP FUNCTION consent_has_unverified_candidate(BIGINT)`, `DROP FUNCTION consent_candidate_event_digest(TEXT,TEXT,TEXT,TEXT,TEXT,BIGINT)`, `DROP TRIGGER protect_consent_withdrawal_candidate_intent ON evidence_intents`, `DROP TABLE consent_withdrawal_drains`, `DROP TABLE consent_withdrawal_candidates`, `DROP FUNCTION protect_consent_withdrawal_candidate_intent()`, `DROP TABLE restore_candidate_runs`, `DROP TABLE withdrawal_completion_attempts`, `DROP TABLE withdrawal_completion_candidates`, `DROP TABLE withdrawal_materialization_candidates`, `DROP TABLE withdrawal_admission_confirmations`, `DROP TABLE withdrawal_admission_attempts`, `DROP TABLE withdrawal_admission_candidates`, `DROP TABLE evidence_operation_namespace`, `DROP TABLE withdrawal_v2_cancellations`, `DROP TABLE evidence_intents`, `DROP TRIGGER users_evidence_owner_id_immutable ON users`, `ALTER TABLE users DROP COLUMN evidence_owner_id`, `DROP FUNCTION prevent_evidence_owner_id_change()`, `DELETE FROM schema_migrations WHERE version IN (21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,36,37,38,39,40,41)`} {
		if _, err := r.db.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	sqlBytes, err := migrationFiles.ReadFile("021_evidence_owner_id.sql")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := r.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, string(sqlBytes)); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	sqlBytes, err = migrationFiles.ReadFile("022_evidence_intents.sql")
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, string(sqlBytes)); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	sqlBytes, err = migrationFiles.ReadFile("023_withdrawal_evidence_v2.sql")
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, string(sqlBytes)); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	sqlBytes, err = migrationFiles.ReadFile("024_withdrawal_v2_attempts.sql")
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, string(sqlBytes)); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	sqlBytes, err = migrationFiles.ReadFile("025_withdrawal_preparation_source.sql")
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, string(sqlBytes)); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var a, b string
	if err = r.db.DB.QueryRowContext(ctx, `SELECT evidence_owner_id FROM users WHERE id=701`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err = r.db.DB.QueryRowContext(ctx, `SELECT evidence_owner_id FROM users WHERE id=702`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	if len(a) != 32 || len(b) != 32 || a == b {
		t.Fatalf("identity collision or malformed: %q %q", a, b)
	}
	unused := "11111111111111111111111111111111"
	if unused == a || unused == b {
		t.Fatal("fixture unexpectedly generated chosen unused identity")
	}
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE users SET evidence_owner_id=$1 WHERE id=701`, unused); err == nil {
		t.Fatal("identifier changed")
	}
	var unchanged string
	if err = r.db.DB.QueryRowContext(ctx, `SELECT evidence_owner_id FROM users WHERE id=701`).Scan(&unchanged); err != nil || unchanged != a {
		t.Fatalf("identity changed: %v", err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO users(username,password_hash,evidence_owner_id) VALUES('duplicate-owner','x',$1)`, a); err == nil {
		t.Fatal("duplicate identity accepted")
	}
	if _, err = r.db.DB.ExecContext(ctx, `INSERT INTO users(username,password_hash) VALUES('new-evidence-owner','x')`); err != nil {
		t.Fatal(err)
	}
	var c string
	if err = r.db.DB.QueryRowContext(ctx, `SELECT evidence_owner_id FROM users WHERE username='new-evidence-owner'`).Scan(&c); err != nil || len(c) != 32 || c == a || c == b {
		t.Fatalf("new identity invalid: %q %v", c, err)
	}
}
