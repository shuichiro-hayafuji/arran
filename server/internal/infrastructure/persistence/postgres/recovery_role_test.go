package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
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
	exec := func(db *sql.DB, query string) {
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
	exec(admin, "CREATE ROLE arran_runtime LOGIN")
	defer cleanup("DROP ROLE arran_runtime")
	exec(admin, fmt.Sprintf("CREATE ROLE arran_migrator LOGIN PASSWORD '%s'", password))
	defer cleanup("DROP ROLE arran_migrator")
	exec(admin, "CREATE DATABASE "+name+" ALLOW_CONNECTIONS false")
	defer cleanup("DROP DATABASE " + name)
	exec(admin, "REVOKE ALL ON DATABASE "+name+" FROM PUBLIC; GRANT CONNECT ON DATABASE "+name+" TO arran_migrator; ALTER DATABASE "+name+" ALLOW_CONNECTIONS true")
	u.Path = "/" + name
	elevated, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("candidate connection failed")
	}
	exec(elevated, "ALTER SCHEMA public OWNER TO arran_migrator")
	elevated.Close()
	u.User = url.UserPassword("arran_migrator", password)
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("migrator connection failed")
	}
	if err = Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec(db, "INSERT INTO users(id,username,password_hash) VALUES(701,'fixture','disabled'); INSERT INTO auth_sessions VALUES('old',701,'disabled',now()+interval '1 day')")
	owner := restoreevidence.RecoveryOwner{Status: "legacy_pending", UserID: 701, RequestedAt: "2025-01-01T00:00:00Z"}
	if err = db.QueryRow("SELECT evidence_owner_id FROM users WHERE id=701").Scan(&owner.OwnerID); err != nil {
		t.Fatal(err)
	}
	m := restoreevidence.RecoveryManifest{RunID: random(), CandidateID: random(), DeletionLedgerID: strings.Repeat("a", 32), DeletionHead: strings.Repeat("b", 64), Database: name, Account: "123456789012", Table: "trial", TableID: "fixed", PrincipalARN: "role", Head: restoreevidence.Head{LedgerID: random(), Generation: 1, Digest: strings.Repeat("a", 64)}, ConsentOwners: []string{strings.Repeat("f", 32)}, Owners: []restoreevidence.RecoveryOwner{owner}}
	if err = db.QueryRow("SELECT oid FROM pg_database WHERE datname=current_database()").Scan(&m.DatabaseOID); err != nil {
		t.Fatal(err)
	}
	exec(db, "UPDATE account_deletion_binding SET ledger_id=repeat('a',32)")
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
	wrong := m
	wrong.ConsentOwners = []string{strings.Repeat("e", 32)}
	try(&offlineWitness{m: wrong}, false)
	wrong = m
	wrong.DeletionHead = strings.Repeat("0", 64)
	try(&offlineWitness{m: wrong}, false)
	wrong = m
	wrong.DatabaseOID++
	try(&offlineWitness{m: wrong}, false)
	exec(admin, "GRANT CONNECT ON DATABASE "+name+" TO arran_runtime")
	try(&offlineWitness{m: m}, false)
	exec(admin, "REVOKE CONNECT ON DATABASE "+name+" FROM arran_runtime")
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
}
