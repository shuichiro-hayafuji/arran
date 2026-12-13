package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

// Explicit allowlist: an unreviewed migration must not silently leave a copy.
const deletionTables = "account_deletion_binding,account_deletion_receipts,admin_notifications,ai_consent_inflight," +
	"ai_consent_policy,ai_consent_policy_lock,ai_consent_policy_versions," +
	"ai_usage_operations,ai_user_consents,auth_attempts," +
	"auth_sessions,chat_purchase_schedule,chat_requests," +
	"chat_states,chat_threads,consent_external_intents," +
	"consent_withdrawal_candidates,consent_withdrawal_drains,consultation_messages," +
	"consultations,csv_financial_items,csv_financial_receipts," +
	"csv_identity_aliases,csv_identity_file_rows,csv_import_batches," +
	"csv_import_evidence,csv_import_previews,csv_mutations," +
	"evidence_intents,evidence_operation_namespace,llm_model_prices," +
	"llm_usage,memories,merchant_rules," +
	"monthly_consultation_usage,monthly_operating_costs,monthly_reviews," +
	"profiles,purchase_csv_decisions,purchase_csv_receipts," +
	"restore_candidate_runs,schema_migrations,service_settings," +
	"sync_consultation_reservations,transaction_change_events,transactions," +
	"user_consultation_limits,users,withdrawal_admission_attempts," +
	"withdrawal_admission_candidates,withdrawal_admission_confirmations,withdrawal_batch_health," +
	"withdrawal_completion_attempts,withdrawal_completion_candidates,withdrawal_materialization_candidates," +
	"withdrawal_requests,withdrawal_v2_cancellations"

func deletionPrefix(owners []string) string {
	if len(owners) == 0 {
		return ""
	}
	h := sha256.New()
	for _, owner := range owners {
		h.Write([]byte(owner))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ReconcileAccountDeletions runs only against a drained database. A committed
// journal entry is irrevocable even if the target commit is lost. The next
// run first replays every entry, including ones newer than the backup.
func ReconcileAccountDeletions(ctx context.Context, targetURL, ledgerURL, name, ledgerID, expectedHead, token string, replay bool) error {
	if ledgerURL == "" || targetURL == ledgerURL {
		return errUnsafeErasure
	}
	ledger, err := sql.Open("pgx", ledgerURL)
	if err != nil {
		return err
	}
	defer ledger.Close()
	j, err := openDeletionJournal(ctx, ledger, ledgerID)
	if err != nil {
		return err
	}
	defer j.close()
	return ApplyAccountDeletions(ctx, targetURL, name, ledgerID, expectedHead, token, replay, j)
}

// DeletionJournal is held exclusively by the maintenance process until the
// database commit returns. The caller owns the lock and must release it.
type DeletionJournal interface {
	Owners() []string
	Digest() string
	Append(context.Context, []string) error
	Valid(context.Context) error
}

func ApplyAccountDeletions(ctx context.Context, targetURL, name, ledgerID, expectedHead, token string, replay bool, j DeletionJournal) error {
	return applyAccountDeletions(ctx, targetURL, name, ledgerID, expectedHead, token, replay, false, "", j)
}

// ApplyPreservedAccountDeletions binds the host's confirmed request set to
// the locked DB. A changed/new request cannot slip past the receipt check.
func ApplyPreservedAccountDeletions(ctx context.Context, targetURL, name, ledgerID, expectedHead, sealed string, recoverOnly bool, j DeletionJournal) error {
	if !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(sealed) {
		return errUnsafeErasure
	}
	return applyAccountDeletions(ctx, targetURL, name, ledgerID, expectedHead, "", false, recoverOnly, sealed, j)
}

func verifySealedRequests(ctx context.Context, tx *sql.Tx, sealed string) error {
	rows, err := tx.QueryContext(ctx, `SELECT u.evidence_owner_id,
 to_char(w.requested_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
 FROM withdrawal_requests w JOIN users u ON u.id=w.user_id
 WHERE w.deletion_requested AND w.completed_at IS NULL
 ORDER BY u.evidence_owner_id COLLATE "C"`)
	if err != nil {
		return err
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var owner, at string
		if err = rows.Scan(&owner, &at); err != nil {
			return err
		}
		h.Write([]byte(owner + " " + at + "\n"))
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != sealed {
		return errUnsafeErasure
	}
	return nil
}

func applyAccountDeletions(ctx context.Context, targetURL, name, ledgerID, expectedHead, token string, replay, recoverOnly bool, sealed string, j DeletionJournal) error {
	if !regexp.MustCompile("^[a-z][a-z0-9_]{0,62}$").MatchString(name) || strings.HasPrefix(name, "arran_restore_") != replay || !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(ledgerID) {
		return errUnsafeErasure
	}
	if targetURL == "" || j == nil {
		return errUnsafeErasure
	}
	db, err := sql.Open("pgx", targetURL)
	if err != nil {
		return err
	}
	defer db.Close()
	if (replay || recoverOnly) && (expectedHead == "" || expectedHead != j.Digest()) {
		return errUnsafeErasure
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL search_path=public,pg_temp; SET LOCAL row_security=off; SET LOCAL synchronous_commit=on; SET LOCAL lock_timeout='3s'`); err != nil {
		return err
	}
	if replay {
		var matches bool
		if !deletionJournalID.MatchString(token) || tx.QueryRowContext(ctx, "SELECT current_setting('arran.restore_token',true)=$1", token).Scan(&matches) != nil || !matches {
			return errUnsafeErasure
		}
	}
	// A pre-receipt backup is upgraded only in its isolated replay transaction.
	// Never migrate an arbitrary database or the live production DB here.
	if replay {
		var installed bool
		if err = tx.QueryRowContext(ctx, "SELECT to_regclass('public.account_deletion_receipts') IS NOT NULL").Scan(&installed); err != nil {
			return err
		}
		if !installed {
			old := strings.Replace(deletionTables, "account_deletion_receipts,", "", 1)
			if checkDeletionTables(ctx, tx, name, old) != nil {
				return errUnsafeErasure
			}
			if _, e := tx.ExecContext(ctx, "LOCK TABLE "+old+" IN ACCESS EXCLUSIVE MODE NOWAIT"); e != nil {
				return e
			}
			if checkErasureEffects(ctx, tx) != nil {
				return errUnsafeErasure
			}
			n, e := appliedPrefix(ctx, tx)
			if e != nil || (n != 39 && n != 40) {
				return errUnsafeErasure
			}
			for _, migration := range migrations[n:41] {
				contents, e := migrationFiles.ReadFile(migration.file)
				if e != nil {
					return e
				}
				if _, e = tx.ExecContext(ctx, string(contents)); e != nil {
					return e
				}
			}
		}
	}
	if err = checkDeletionIsolation(ctx, tx, name); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "LOCK TABLE "+deletionTables+" IN ACCESS EXCLUSIVE MODE NOWAIT"); err != nil {
		return err
	}
	n, err := appliedPrefix(ctx, tx)
	if err != nil || n != 41 {
		return errUnsafeErasure
	}
	var prefix int
	var digest string
	if err = tx.QueryRowContext(ctx, "SELECT applied_count,applied_digest FROM account_deletion_binding WHERE singleton AND ledger_id=$1 FOR UPDATE", ledgerID).Scan(&prefix, &digest); err != nil {
		return err
	}
	owners := j.Owners()
	if prefix < 0 || prefix > len(owners) || deletionPrefix(owners[:prefix]) != digest {
		return errUnsafeErasure
	}
	if sealed != "" {
		if !recoverOnly && prefix != len(owners) {
			return errUnsafeErasure
		}
		if err = verifySealedRequests(ctx, tx, sealed); err != nil {
			return err
		}
	}
	if err = checkErasureEffects(ctx, tx); err != nil {
		return err
	}
	for index, owner := range owners {
		// In the original DB every unapplied entry must still have the
		// matching explicit request; only restored backups may predate it.
		if err = eraseAccountRows(ctx, tx, owner, !recoverOnly || index < prefix); err != nil {
			return err
		}
	}
	if !replay && !recoverOnly {
		rows, e := tx.QueryContext(ctx, `SELECT u.evidence_owner_id FROM withdrawal_requests w JOIN users u ON u.id=w.user_id
    WHERE w.deletion_requested AND w.completed_at IS NULL
    AND w.requested_at < date_trunc('day',CURRENT_TIMESTAMP,'Asia/Tokyo')
    ORDER BY u.evidence_owner_id`)
		if e != nil {
			return e
		}
		var pending []string
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			pending = append(pending, id)
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return e
		}
		for _, owner := range pending {
			if err = eraseAccountRows(ctx, tx, owner, false); err != nil {
				return err
			}
		}
		// The primary transaction is still reversible. Do not commit the target
		// until the independent journal has committed and verified its own write.
		if len(pending) > 0 {
			if err = j.Append(ctx, pending); err != nil {
				return err
			}
		}
	}
	owners = j.Owners()
	// Reconstruct from the verified journal, even if the dump predates the
	// request. An absent or inactive account alone is never completion.
	for _, owner := range owners {
		lookup := identity.DeletionLookup(identity.DeletionReceipt(owner))
		if _, err = tx.ExecContext(ctx, "INSERT INTO account_deletion_receipts(lookup_hash) VALUES ($1) ON CONFLICT DO NOTHING", lookup); err != nil {
			return err
		}
		var present bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM account_deletion_receipts WHERE lookup_hash=$1)", lookup).Scan(&present); err != nil || !present {
			return errUnsafeErasure
		}
	}
	var recorded int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM account_deletion_receipts").Scan(&recorded); err != nil || recorded != len(owners) {
		return errUnsafeErasure
	}
	result, err := tx.ExecContext(ctx, `UPDATE account_deletion_binding SET applied_count=$1,applied_digest=$2 WHERE singleton AND ledger_id=$3`, len(owners), deletionPrefix(owners), ledgerID)
	if err != nil {
		return err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return errUnsafeErasure
	}
	if err = checkDeletionIsolation(ctx, tx, name); err != nil {
		return err
	}
	if err = j.Valid(ctx); err != nil {
		return err
	}
	return tx.Commit()
}

func checkDeletionIsolation(ctx context.Context, tx *sql.Tx, name string) error {
	return checkDeletionTables(ctx, tx, name, deletionTables)
}
func checkDeletionTables(ctx context.Context, tx *sql.Tx, name, tables string) error {
	var ok bool
	if _, err := tx.ExecContext(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
		return err
	}
	err := tx.QueryRowContext(ctx, `SELECT current_database()=$1 AND current_schema()='public'
 AND NOT has_database_privilege('arran_runtime',current_database(),'CONNECT')
 AND NOT EXISTS(SELECT FROM pg_stat_activity WHERE datid=(SELECT oid FROM pg_database WHERE datname=current_database()) AND pid<>pg_backend_pid())
 AND NOT EXISTS(SELECT FROM pg_prepared_xacts WHERE database=current_database())
 AND (SELECT string_agg(c.relname,',' ORDER BY c.relname COLLATE "C") FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname='public' AND c.relkind='r' AND c.relpersistence='p')=$2
 AND NOT EXISTS(SELECT FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname !~ '^pg_'
 AND c.relkind IN ('r','p','f','m') AND (n.nspname<>'public' OR c.relkind<>'r' OR c.relpersistence<>'p'))`, name, tables).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return errUnsafeErasure
	}
	return nil
}
