package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type offlineWitness struct {
	m     restoreevidence.RecoveryManifest
	reads int
	lose  bool
}

func (w *offlineWitness) Inspect(context.Context) (restoreevidence.RecoveryManifest, error) {
	w.reads++
	return w.m, nil
}
func (w *offlineWitness) Valid(context.Context) error {
	if w.lose && w.reads >= 2 {
		return errEvidenceIntentUnknown
	}
	return nil
}

// This test requires a dedicated empty cluster. It never reuses an existing
// migrator/runtime role or an existing recovery database.
func TestRecoveryMigrator(t *testing.T) {
	raw := os.Getenv("ARRAN_RECOVERY_ROLE_TEST_DATABASE_URL")
	journalURL := os.Getenv("ARRAN_RECOVERY_ROLE_TEST_JOURNAL_URL")
	if raw == "" || journalURL == "" {
		t.Skip("disposable cluster without Arran roles required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.User.Username() != "postgres" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		t.Fatal("requires disposable local postgres")
	}
	admin, err := sql.Open("pgx", raw)
	if err != nil {
		t.Fatal("invalid bootstrap URL")
	}
	defer admin.Close()
	random := func() string {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(b)
	}
	execSQL := func(db *sql.DB, query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal("disposable recovery fixture failed", err)
		}
	}
	cleanup := func(q string) {
		if _, err := admin.Exec(q); err != nil {
			t.Error("recovery fixture cleanup failed")
		}
	}
	name := "arran_restore_" + random()
	password := random()
	execSQL(admin, "CREATE ROLE arran_runtime LOGIN PASSWORD '"+password+"'")
	defer cleanup("DROP ROLE arran_runtime")
	execSQL(admin, fmt.Sprintf("CREATE ROLE arran_migrator LOGIN PASSWORD '%s'", password))
	defer cleanup("DROP ROLE arran_migrator")
	execSQL(admin, "CREATE DATABASE "+name+" ALLOW_CONNECTIONS false")
	defer cleanup("DROP DATABASE " + name)
	execSQL(admin, "REVOKE ALL ON DATABASE "+name+" FROM PUBLIC; GRANT CONNECT ON DATABASE "+name+" TO arran_migrator; ALTER DATABASE "+name+" ALLOW_CONNECTIONS true")
	u.Path = "/" + name
	elevated, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("candidate connection failed")
	}
	execSQL(elevated, "ALTER SCHEMA public OWNER TO arran_migrator")
	elevated.Close()
	adminUser := u.User
	u.User = url.UserPassword("arran_migrator", password)
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("migrator connection failed")
	}
	if err = Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	execSQL(db, "INSERT INTO users(id,username,password_hash) VALUES(701,'fixture','disabled'); INSERT INTO auth_sessions VALUES('old',701,'disabled',now()+interval '1 day')")
	owner := restoreevidence.RecoveryOwner{Status: "legacy_pending", UserID: 701, RequestedAt: "2025-01-01T00:00:00Z"}
	if err = db.QueryRow("SELECT evidence_owner_id FROM users WHERE id=701").Scan(&owner.OwnerID); err != nil {
		t.Fatal(err)
	}
	m := restoreevidence.RecoveryManifest{RunID: random(), CandidateID: random(), DeletionLedgerID: strings.Repeat("a", 32), DeletionHead: strings.Repeat("b", 64), Database: name, Account: "123456789012", Table: "trial", TableID: "fixed", PrincipalARN: "role", Head: restoreevidence.Head{LedgerID: random(), Generation: 1, Digest: strings.Repeat("a", 64)}, ConsentOwners: []string{strings.Repeat("f", 32)}, Owners: []restoreevidence.RecoveryOwner{owner}}
	if err = db.QueryRow("SELECT oid FROM pg_database WHERE datname=current_database()").Scan(&m.DatabaseOID); err != nil {
		t.Fatal(err)
	}
	execSQL(db, "UPDATE account_deletion_binding SET ledger_id=repeat('a',32)")
	m.DeletionHead = journalNext(journalHash("arran-deletions-v1:"+m.DeletionLedgerID), 1, m.ConsentOwners[0])
	if _, err := db.Exec("UPDATE account_deletion_binding SET applied_count=1,applied_digest=$1", deletionPrefix(m.ConsentOwners)); err != nil {
		t.Fatal(err)
	}
	db.Close()
	try := func(w *offlineWitness, want bool) {
		t.Helper()
		err := ApplyIsolatedRecovery(ctx, u.String(), journalURL, w)
		if (err == nil) != want {
			t.Fatalf("expected successful recovery=%v, inspections=%d: %v", want, w.reads, err)
		}
	}
	if CheckRecoveryCandidate(ctx, u.String(), m) == nil {
		t.Fatal("preflight accepted missing candidate identity")
	}
	try(&offlineWitness{m: m}, false) // database lacks a fresh administrator-issued identity
	execSQL(admin, "ALTER DATABASE "+name+" SET arran.recovery_candidate_id = '"+m.CandidateID+"'")
	if CheckRecoveryCandidate(ctx, u.String(), m) != nil {
		t.Fatal("preflight rejected bound candidate")
	}
	wrong := m
	wrong.ConsentOwners = []string{strings.Repeat("e", 32)}
	try(&offlineWitness{m: wrong}, false)
	wrong = m
	wrong.DeletionHead = strings.Repeat("0", 64)
	try(&offlineWitness{m: wrong}, false)
	wrong = m
	wrong.DatabaseOID++
	if CheckRecoveryCandidate(ctx, u.String(), wrong) == nil {
		t.Fatal("preflight accepted wrong database")
	}
	try(&offlineWitness{m: wrong}, false)
	execSQL(admin, "GRANT CONNECT ON DATABASE "+name+" TO arran_runtime")
	try(&offlineWitness{m: m}, false)
	runtimeURL := *u
	runtimeURL.User = url.UserPassword("arran_runtime", password)
	other, err := sql.Open("pgx", runtimeURL.String())
	if err != nil || other.PingContext(ctx) != nil {
		t.Fatal("runtime fixture failed")
	}
	defer other.Close()
	execSQL(admin, "REVOKE CONNECT ON DATABASE "+name+" FROM arran_runtime")
	// Revoking CONNECT does not disconnect an existing runtime session. A
	// non-superuser migrator sees its database OID but not its backend_type.
	db, err = sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("migrator fixture failed")
	}
	defer db.Close()
	checkIsolation := func(want bool) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if (checkDeletionIsolation(ctx, tx, name) == nil) != want {
			t.Fatalf("isolation expected %v", want)
		}
	}
	checkIsolation(false)
	other.Close()
	checkIsolation(true)
	db.Close()
	w := &offlineWitness{m: m, lose: true}
	try(w, false)
	if w.reads < 2 {
		t.Fatal("failed before lease check")
	}
	db, err = sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("candidate connection failed")
	}
	var ok bool
	if err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM auth_sessions) AND NOT EXISTS(SELECT 1 FROM withdrawal_requests)").Scan(&ok); err != nil || !ok {
		t.Fatal("lost lease committed")
	}
	try(&offlineWitness{m: m}, false)
	db.Close()
	try(&offlineWitness{m: m}, true)
	db, err = sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("candidate connection failed")
	}
	defer db.Close()
	if err = db.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM auth_sessions) AND EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=701 AND completed_at IS NULL) AND NOT has_database_privilege('arran_runtime',current_database(),'CONNECT')").Scan(&ok); err != nil || !ok {
		t.Fatal("unsafe candidate", err)
	}

	var previous string
	if err = db.QueryRow("SELECT plan_digest FROM restore_candidate_runs WHERE run_id=$1", m.RunID).Scan(&previous); err != nil {
		t.Fatal(err)
	}
	db.Close()
	try(&offlineWitness{m: m}, true)
	wrong = m
	wrong.RunID = random()
	try(&offlineWitness{m: wrong}, false)
	wrong.CandidateID = random()
	try(&offlineWitness{m: wrong}, false)
	host := os.Getenv("ARRAN_RECOVERY_ROLE_TEST_CONTAINER")
	if !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(host) {
		t.Fatal("disposable docker host required")
	}
	dump, err := exec.CommandContext(ctx, "docker", "exec", host, "pg_dump", "-Fc", "-U", "postgres", name).Output()
	if err != nil {
		t.Fatal("candidate dump failed")
	}
	second := "arran_restore_" + random()
	execSQL(admin, "CREATE DATABASE "+second+" ALLOW_CONNECTIONS false")
	defer cleanup("DROP DATABASE " + second)
	execSQL(admin, "REVOKE ALL ON DATABASE "+second+" FROM PUBLIC; GRANT CONNECT ON DATABASE "+second+" TO arran_migrator; ALTER DATABASE "+second+" ALLOW_CONNECTIONS true")
	u.Path = "/" + second
	adminURL := *u
	adminURL.User = adminUser
	elevated, err = sql.Open("pgx", adminURL.String())
	if err != nil {
		t.Fatal("failed to open second candidate")
	}
	execSQL(elevated, "ALTER SCHEMA public OWNER TO arran_migrator")
	elevated.Close()
	restore := exec.CommandContext(ctx, "docker", "exec", "-i", host, "pg_restore", "--no-owner", "--no-acl", "--exit-on-error", "--single-transaction", "-U", "arran_migrator", "-d", second)
	restore.Stdin = bytes.NewReader(dump)
	if err = restore.Run(); err != nil {
		t.Fatal("candidate restore failed")
	}
	next := m
	next.Database = second
	next.RunID = random()
	next.CandidateID = random()
	if err = admin.QueryRow("SELECT oid FROM pg_database WHERE datname=$1", second).Scan(&next.DatabaseOID); err != nil {
		t.Fatal(err)
	}
	try(&offlineWitness{m: next}, false)
	execSQL(admin, "ALTER DATABASE "+second+" SET arran.recovery_candidate_id = '"+next.CandidateID+"'")
	try(&offlineWitness{m: next}, true)
	try(&offlineWitness{m: next}, true)
	wrong = next
	wrong.Head.Generation++
	try(&offlineWitness{m: wrong}, false)
	db, err = sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("failed to verify second candidate")
	}
	defer db.Close()
	if err = db.QueryRow(`SELECT count(*)=2 AND bool_or(run_id=$1 AND plan_digest=$2) AND bool_or(run_id=$3 AND candidate_id=$4)
 FROM restore_candidate_runs`, m.RunID, previous, next.RunID, next.CandidateID).Scan(&ok); err != nil || !ok {
		t.Fatal("recovery history not preserved", err)
	}
}
