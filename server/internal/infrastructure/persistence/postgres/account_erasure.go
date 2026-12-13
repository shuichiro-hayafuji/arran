package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

var errUnsafeErasure = errors.New("cannot establish safe account erasure")

// Delete children explicitly before parents. Immutable evidence and unresolved
// operations are barriers, never disposable children.
var erasureChildren = []string{
	"csv_financial_items", "csv_financial_receipts", "transaction_change_events", "csv_mutations",
	"csv_import_evidence", "csv_import_batches", "csv_identity_aliases", "csv_identity_file_rows",
	"purchase_csv_receipts", "purchase_csv_decisions", "csv_import_previews", "chat_purchase_schedule",
	"chat_threads", "chat_requests", "chat_states", "consultation_messages", "consultations",
	"transactions", "merchant_rules", "memories", "monthly_reviews", "profiles",
	"auth_sessions", "user_consultation_limits", "monthly_consultation_usage", "admin_notifications",
	"sync_consultation_reservations", "ai_usage_operations", "llm_usage", "ai_user_consents", "withdrawal_requests",
}

// The caller verifies the migration history, locks the complete schema and
// excludes writers. Reject unexpected FK side effects even in other schemas.
func checkErasureEffects(ctx context.Context, tx *sql.Tx) error {
	migration, err := migrationFiles.ReadFile("034_consent_withdrawal_candidates.sql")
	if err != nil {
		return err
	}
	_, suffix, ok := strings.Cut(string(migration), "CREATE FUNCTION protect_unwitnessed_consent_withdrawal() RETURNS trigger AS $$")
	if !ok {
		return errUnsafeErasure
	}
	body, _, ok := strings.Cut(suffix, "$$ LANGUAGE plpgsql;")
	if !ok {
		return errUnsafeErasure
	}
	var unsafe bool
	err = tx.QueryRowContext(ctx, `WITH local_tables AS (
 SELECT oid,relname,relrowsecurity,relforcerowsecurity FROM pg_catalog.pg_class
 WHERE relnamespace=current_schema()::regnamespace AND relkind IN ('r','p')
 )
 SELECT EXISTS(SELECT 1 FROM local_tables WHERE relrowsecurity OR relforcerowsecurity)
 OR EXISTS(SELECT 1 FROM pg_inherits WHERE inhparent IN (SELECT oid FROM local_tables) OR inhrelid IN (SELECT oid FROM local_tables))
 OR EXISTS(SELECT 1 FROM pg_rewrite WHERE ev_class IN (SELECT oid FROM local_tables))
 OR EXISTS(
 SELECT 1 FROM pg_trigger t JOIN local_tables r ON r.oid=t.tgrelid JOIN pg_proc p ON p.oid=t.tgfoid
 WHERE NOT t.tgisinternal AND (r.relname IN ('account_deletion_receipts','account_deletion_binding','schema_migrations')
 OR ((t.tgtype & 8)<>0 AND r.relname=ANY($1::text[])))
 AND NOT (r.relname='ai_user_consents' AND t.tgname='protect_unwitnessed_consent_withdrawal'
 AND t.tgtype=31 AND p.proname=t.tgname AND p.pronamespace=current_schema()::regnamespace
 AND p.prosrc=$2 AND NOT p.prosecdef AND p.proconfig IS NULL))
 OR EXISTS(
 SELECT 1 FROM pg_constraint k JOIN local_tables parent ON parent.oid=k.confrelid
 LEFT JOIN local_tables child ON child.oid=k.conrelid
 WHERE k.contype='f' AND ((parent.relname='account_deletion_binding' AND k.confupdtype NOT IN ('a','r'))
 OR (k.confdeltype NOT IN ('a','r') AND (
 child.oid IS NULL OR NOT k.convalidated OR k.confdeltype<>'c' OR NOT (
 EXISTS(SELECT 1 FROM unnest(k.conkey,k.confkey) AS pair(src,dst)
 JOIN pg_attribute s ON s.attrelid=k.conrelid AND s.attnum=pair.src
 JOIN pg_attribute d ON d.attrelid=k.confrelid AND d.attnum=pair.dst
 WHERE s.attname='user_id' AND d.attname=CASE WHEN parent.relname='users' THEN 'id' ELSE 'user_id' END)
 OR (parent.relname='consultations' AND child.relname IN ('consultation_messages','chat_threads')
 AND k.conkey=ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid=k.conrelid AND attname='consultation_id')]
 AND k.confkey=ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid=k.confrelid AND attname='id')])
 )))))`, append([]string{"users", "auth_attempts"}, erasureChildren...), body).Scan(&unsafe)
	if err != nil {
		return err
	}
	if unsafe {
		return errUnsafeErasure
	}
	return nil
}

// Never infer ownership from a recycled numeric ID or username. Replay may
// target a backup predating the application, or one already scrubbed.
func prepareAccountErasure(ctx context.Context, tx *sql.Tx, ownerID string, replay bool) (int64, string, error) {
	decoded, err := hex.DecodeString(ownerID)
	if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != ownerID {
		return 0, "", errUnsafeErasure
	}
	if err = checkErasureEffects(ctx, tx); err != nil {
		return 0, "", err
	}
	var id int64
	var username string
	var requested sql.NullBool
	err = tx.QueryRowContext(ctx, `SELECT u.id,u.username,w.deletion_requested FROM users u
 LEFT JOIN withdrawal_requests w ON w.user_id=u.id WHERE u.evidence_owner_id=$1 FOR UPDATE OF u`, ownerID).Scan(&id, &username, &requested)
	if replay && errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	if id <= 0 || username == "" || (!requested.Valid && !replay) || (requested.Valid && !requested.Bool) {
		return 0, "", errUnsafeErasure
	}
	busy, err := withdrawalUnresolvedWork(ctx, tx, id)
	if err != nil {
		return 0, "", err
	}
	if busy {
		return 0, "", errUnsafeErasure
	}
	var blocked bool
	err = tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM evidence_intents WHERE user_id=$1 OR owner_id=$2)
 OR EXISTS(SELECT 1 FROM evidence_operation_namespace WHERE owner_user_id=$1)
 OR EXISTS(SELECT 1 FROM ai_user_consents WHERE user_id=$1 AND withdrawal_pending)
 OR EXISTS(SELECT 1 FROM consultations c JOIN consultation_messages m ON c.id=m.consultation_id
 WHERE (c.user_id=$1 OR m.user_id=$1) AND c.user_id IS DISTINCT FROM m.user_id)
 OR EXISTS(SELECT 1 FROM consultations c JOIN chat_threads t ON c.id=t.consultation_id
 WHERE (c.user_id=$1 OR t.user_id=$1) AND c.user_id IS DISTINCT FROM t.user_id)`, id, ownerID).Scan(&blocked)
	if err != nil {
		return 0, "", err
	}
	if blocked {
		return 0, "", errUnsafeErasure
	}
	return id, username, nil
}

// Caller owns the transaction and must roll back on any error. This is not
// authorization: normal runs require durable independent recording first;
// replay requires a verified external record and an isolated restore target.
func eraseAccountRows(ctx context.Context, tx *sql.Tx, ownerID string, replay bool) error {
	id, username, err := prepareAccountErasure(ctx, tx, ownerID, replay)
	if err != nil || id == 0 {
		return err
	}
	for _, table := range erasureChildren {
		if _, err = tx.ExecContext(ctx, "DELETE FROM ONLY "+table+" WHERE user_id=$1", id); err != nil {
			return fmt.Errorf("erase %s: %w", table, err)
		}
	}
	// The IP limiter may be shared. Only the user-specific key is attributable.
	digest := sha256.Sum256([]byte("user:" + username))
	key := hex.EncodeToString(digest[:])
	if _, err = tx.ExecContext(ctx, "DELETE FROM ONLY auth_attempts WHERE key=$1", key); err != nil {
		return err
	}
	var removed int64
	if err = tx.QueryRowContext(ctx, "DELETE FROM ONLY users WHERE id=$1 AND evidence_owner_id=$2 RETURNING id", id, ownerID).Scan(&removed); err != nil {
		return err
	}
	if removed != id {
		return errUnsafeErasure
	}
	checks := []string{"EXISTS(SELECT 1 FROM users WHERE id=$1)", "EXISTS(SELECT 1 FROM auth_attempts WHERE key=$2)"}
	for _, table := range erasureChildren {
		checks = append(checks, "EXISTS(SELECT 1 FROM "+table+" WHERE user_id=$1)")
	}
	var remains bool
	if err = tx.QueryRowContext(ctx, "SELECT "+strings.Join(checks, " OR "), id, key).Scan(&remains); err != nil {
		return err
	}
	if remains {
		return errUnsafeErasure
	}
	return nil
}
