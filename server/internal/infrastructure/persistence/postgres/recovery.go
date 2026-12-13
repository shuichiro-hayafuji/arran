package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// RecoverySource is implemented by the dedicated recovery bridge only in the
// command composition. The implementation must pin the manifest and AWS table.
type RecoverySource interface {
	Inspect(context.Context) (restoreevidence.RecoveryManifest, error)
	Valid(context.Context) error
}

// CheckRecoveryCandidate is a read-only preflight before acquiring any
// long-lived lease. All checks are repeated inside the recovery transaction.
func CheckRecoveryCandidate(ctx context.Context, url string, m restoreevidence.RecoveryManifest) error {
	db, err := openDatabase(ctx, url, checkSchema)
	if err != nil {
		return errEvidenceIntentUnknown
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SET LOCAL search_path=public,pg_temp"); err != nil || checkDeletionIsolation(ctx, tx, m.Database) != nil {
		return errEvidenceIntentUnknown
	}
	return checkCandidateIdentity(ctx, tx, m)
}

func checkCandidateIdentity(ctx context.Context, tx *sql.Tx, m restoreevidence.RecoveryManifest) error {
	fail := errEvidenceIntentUnknown
	if _, err := tx.ExecContext(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
		return fail
	}
	var safe bool
	err := tx.QueryRowContext(ctx, `SELECT current_database()=$1 AND current_database() ~ '^arran_restore_[a-z0-9_]+$'
 AND current_user='arran_migrator' AND session_user=current_user
 AND NOT has_database_privilege('arran_runtime',d.oid,'CONNECT')
 AND d.datdba='postgres'::regrole AND NOT has_database_privilege(current_user,d.oid,'CREATE')
 AND NOT EXISTS(SELECT 1 FROM pg_roles r WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> current_user AND has_database_privilege(r.oid,d.oid,'CONNECT'))
 AND NOT EXISTS(SELECT 1 FROM pg_roles member JOIN pg_roles inherited ON inherited.oid<>member.oid AND pg_has_role(member.oid,inherited.oid,'MEMBER') WHERE member.rolname IN ('arran_migrator','arran_runtime'))
 AND NOT EXISTS(SELECT 1 FROM pg_prepared_xacts WHERE database=current_database())
 AND NOT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datid=d.oid AND pid<>pg_backend_pid())
 AND NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname IN ('arran_runtime','arran_migrator') AND (rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication OR rolbypassrls))
 AND EXISTS (SELECT FROM pg_db_role_setting WHERE setdatabase=d.oid AND setrole=0
             AND ('arran.recovery_candidate_id=' || $3::text)=ANY(setconfig))
 FROM pg_database d WHERE d.datname=current_database() AND d.oid=$2::oid`, m.Database, m.DatabaseOID, m.CandidateID).Scan(&safe)
	if err != nil || !safe {
		return fail
	}
	return nil
}

// ApplyIsolatedRecovery never grants CONNECT or starts the app. Any error means
// the candidate stays offline, including when a commit response was lost.
func ApplyIsolatedRecovery(ctx context.Context, url, journalURL string, source RecoverySource) error {
	fail := errEvidenceIntentUnknown
	if source == nil || journalURL == "" || journalURL == url {
		return fail
	}
	m, err := source.Inspect(ctx)
	if err != nil {
		return fail
	}
	ledger, err := sql.Open("pgx", journalURL)
	if err != nil {
		return fail
	}
	defer ledger.Close()
	journal, err := openDeletionJournal(ctx, ledger, m.DeletionLedgerID)
	if err != nil {
		return fail
	}
	defer journal.close()
	return ApplyRecoveryWithJournal(ctx, url, source, m, journal)
}

// ApplyRecoveryWithJournal requires the caller to hold both leases until
// the candidate has committed and both witnesses have been rechecked.
func ApplyRecoveryWithJournal(ctx context.Context, url string, source RecoverySource, m restoreevidence.RecoveryManifest, journal DeletionJournal) error {
	fail := errEvidenceIntentUnknown
	if source == nil || journal == nil || journal.Digest() != m.DeletionHead {
		return fail
	}
	owners := journal.Owners()
	known := map[string]bool{}
	for _, id := range owners {
		known[id] = true
	}
	for _, o := range m.Owners {
		if known[o.OwnerID] {
			return fail
		}
		known[o.OwnerID] = true
	}
	for _, id := range m.ConsentOwners {
		if !known[id] {
			return fail
		}
	}
	db, err := openDatabase(ctx, url, checkSchema)
	if err != nil {
		return fail
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fail
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SET LOCAL search_path = public, pg_temp; SET LOCAL row_security=off; SET LOCAL synchronous_commit=on; SET LOCAL lock_timeout='5s'"); err != nil {
		return fail
	}
	var candidate bool
	if tx.QueryRowContext(ctx, "SELECT current_database()=$1 AND current_database() ~ '^arran_restore_[a-z0-9_]+$' AND current_user='arran_migrator' AND session_user=current_user AND oid=$2::oid FROM pg_database WHERE datname=current_database()", m.Database, m.DatabaseOID).Scan(&candidate) != nil || !candidate {
		return fail
	}
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+deletionTables+" IN ACCESS EXCLUSIVE MODE NOWAIT"); err != nil {
		return fail
	}
	check := func() error {
		if checkDeletionIsolation(ctx, tx, m.Database) != nil || checkErasureEffects(ctx, tx) != nil || journal.Valid(ctx) != nil {
			return fail
		}
		var matched bool
		if tx.QueryRowContext(ctx, "SELECT ledger_id=$1 AND applied_count=$2 AND applied_digest=$3 FROM account_deletion_binding WHERE singleton", m.DeletionLedgerID, len(owners), deletionPrefix(owners)).Scan(&matched) != nil || !matched {
			return fail
		}

		if checkCandidateIdentity(ctx, tx, m) != nil || source.Valid(ctx) != nil {
			return fail
		}
		return nil
	}
	if version, err := appliedPrefix(ctx, tx); err != nil || version != len(migrations) || check() != nil {
		return fail
	}
	if err := applyRecoveryTx(ctx, tx, m); err != nil {
		return fail
	}
	after, err := source.Inspect(ctx)
	if err != nil || !reflect.DeepEqual(m, after) || check() != nil {
		return fail
	}
	if tx.Commit() != nil || source.Valid(ctx) != nil || journal.Valid(ctx) != nil {
		return fail
	}
	return nil
}

func applyRecoveryTx(ctx context.Context, tx *sql.Tx, m restoreevidence.RecoveryManifest) error {
	fail := errEvidenceIntentUnknown
	b, err := json.Marshal(m)
	if err != nil {
		return fail
	}
	hash := sha256.Sum256(b)
	digest := hex.EncodeToString(hash[:])
	if _, err = restoreevidence.ParseRecoveryManifest(b, digest, time.Now()); err != nil {
		return fail
	}
	if _, err = tx.ExecContext(ctx, "SET LOCAL lock_timeout='5s'"); err != nil {
		return fail
	}
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(1634890337,1)"); err != nil {
		return fail
	}
	for _, table := range []string{"users", "auth_sessions", "withdrawal_requests", "withdrawal_batch_health", "ai_user_consents", "ai_consent_inflight", "ai_usage_operations", "chat_requests", "admin_notifications", "sync_consultation_reservations", "evidence_intents", "consent_external_intents", "consent_withdrawal_candidates", "restore_candidate_runs"} {
		if _, err = tx.ExecContext(ctx, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return fail
		}
		var unsafe bool
		if tx.QueryRowContext(ctx, "SELECT relrowsecurity OR relforcerowsecurity OR relhassubclass FROM pg_class WHERE oid=to_regclass($1) AND relkind='r'", table).Scan(&unsafe) != nil || unsafe {
			return fail
		}
	}
	var replay bool
	var expectedCount int64
	if tx.QueryRowContext(ctx, "SELECT count(*),count(*) FILTER (WHERE candidate_id=$1)>0 FROM restore_candidate_runs", m.CandidateID).Scan(&expectedCount, &replay) != nil {
		return fail
	}
	if !replay {
		expectedCount++
	}
	check := func(final bool) error {
		var ok bool
		if tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM users)=$1 AND NOT EXISTS(SELECT 1 FROM evidence_intents)
 AND NOT EXISTS(SELECT 1 FROM consent_external_intents) AND NOT EXISTS(SELECT 1 FROM consent_withdrawal_candidates)`, len(m.Owners)).Scan(&ok) != nil || !ok {
			return fail
		}
		if final {
			if tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM auth_sessions)
 AND NOT EXISTS(SELECT 1 FROM ai_user_consents WHERE granted_version IS NOT NULL OR withdrawal_pending OR consent_generation<=0)
 AND (SELECT count(*) FROM ai_user_consents)=$1
 AND EXISTS(SELECT 1 FROM withdrawal_batch_health WHERE singleton AND checked_at='epoch')
 AND (SELECT count(*) FROM restore_candidate_runs)=$8 AND EXISTS(SELECT 1 FROM restore_candidate_runs WHERE offline_recovery AND run_id=$2 AND candidate_id=$3 AND ledger_id=$4 AND head_generation=$5 AND head_digest=$6 AND plan_digest=$7)`, len(m.Owners), m.RunID, m.CandidateID, m.Head.LedgerID, int64(m.Head.Generation), m.Head.Digest, digest, expectedCount).Scan(&ok) != nil || !ok {
				return fail
			}
		}
		for _, o := range m.Owners {
			var active bool
			var requested, completed sql.NullTime
			var deletion sql.NullBool
			if tx.QueryRowContext(ctx, `SELECT u.is_active,w.requested_at,w.completed_at,w.deletion_requested FROM users u LEFT JOIN withdrawal_requests w ON w.user_id=u.id WHERE u.id=$1 AND u.evidence_owner_id=$2`, o.UserID, o.OwnerID).Scan(&active, &requested, &completed, &deletion) != nil {
				return fail
			}
			// A deletion request is never reconstructed from a legacy withdrawal.
			// The independently pinned roster and surviving DB must both contain it.
			if (deletion.Valid && deletion.Bool) != (o.Status == "deletion_pending") {
				return fail
			}
			matches := func(t sql.NullTime, s string) bool {
				if !t.Valid {
					return !final || s == ""
				}
				return t.Time.UTC().Format(time.RFC3339Nano) == s
			}
			if !matches(requested, o.RequestedAt) || !matches(completed, o.CompletedAt) || (!active && o.Status != "legacy_completed") || (final && active != (o.Status != "legacy_completed")) {
				return fail
			}
			busy, err := withdrawalUnresolvedWork(ctx, tx, o.UserID)
			if err != nil || busy {
				return fail
			}
		}
		return nil
	}
	if replay {
		return check(true)
	}
	if check(false) != nil {
		return fail
	}
	if err := applyWithdrawalRoster(ctx, tx, m.Owners); err != nil {
		return fail
	}
	// Never copy consent from a backup or infer DB generations from DynamoDB
	// epochs. End every old session and force explicit consent after a new login.
	for _, query := range []string{
		"DELETE FROM auth_sessions",
		"UPDATE withdrawal_batch_health SET checked_at='epoch' WHERE singleton",
		`INSERT INTO ai_user_consents(user_id,granted_version,withdrawal_pending) SELECT id,NULL,TRUE FROM users
 ON CONFLICT(user_id) DO UPDATE SET granted_version=NULL,withdrawal_pending=TRUE,updated_at=CURRENT_TIMESTAMP`,
		"UPDATE ai_user_consents SET withdrawal_pending=FALSE WHERE withdrawal_pending",
	} {
		if _, err = tx.ExecContext(ctx, query); err != nil {
			return fail
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO restore_candidate_runs(run_id,candidate_id,ledger_id,head_generation,head_digest,plan_digest,offline_recovery) VALUES($1,$2,$3,$4,$5,$6,true)`, m.RunID, m.CandidateID, m.Head.LedgerID, int64(m.Head.Generation), m.Head.Digest, digest); err != nil {
		return fail
	}
	if _, err = tx.ExecContext(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return fail
	}
	return check(true)
}

// applyWithdrawalRoster is intentionally limited to logical retirement. It
// neither reactivates an account nor deletes any consultation or transaction.
func applyWithdrawalRoster(ctx context.Context, tx *sql.Tx, owners []restoreevidence.RecoveryOwner) error {
	for _, o := range owners {
		if o.Status == "active" || o.Status == "deletion_pending" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO withdrawal_requests(user_id,requested_at,completed_at) VALUES($1,$2::text::timestamptz,NULLIF($3::text,'')::timestamptz)
 ON CONFLICT(user_id) DO UPDATE SET completed_at=EXCLUDED.completed_at WHERE withdrawal_requests.requested_at=EXCLUDED.requested_at AND withdrawal_requests.completed_at IS NULL`, o.UserID, o.RequestedAt, o.CompletedAt); err != nil {
			return errEvidenceIntentUnknown
		}
		if o.Status == "legacy_completed" {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET is_active=FALSE WHERE id=$1 AND evidence_owner_id=$2`, o.UserID, o.OwnerID); err != nil {
				return errEvidenceIntentUnknown
			}
		}
	}
	return nil
}
