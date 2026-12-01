package postgres

import (
	"context"
	"errors"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"os"
	"testing"
)

func TestAIConsentGeneration(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := identity.WithUser(context.Background(), 701)
	if _, err := r.db.Exec(`UPDATE ai_consent_policy SET version='v1',description='policy' WHERE singleton=TRUE`); err != nil {
		t.Fatal(err)
	}
	if err := r.GrantConsentAtGeneration(ctx, 701, "v1", 0); err != nil {
		t.Fatal(err)
	}
	if err := r.WithdrawConsent(ctx, 701); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(r.GrantConsentAtGeneration(ctx, 701, "v1", 0), identity.ErrConsentRequired) {
		t.Fatal("stale grant accepted")
	}
	var generation int64
	if err := r.db.QueryRow(`SELECT consent_generation FROM ai_user_consents WHERE user_id=701`).Scan(&generation); err != nil || generation != 2 {
		t.Fatalf("generation=%d err=%v", generation, err)
	}
	if err := r.GrantConsentAtGeneration(ctx, 701, "v1", generation); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := r.WithConsent(ctx, 701, "v1", func(context.Context) error { called = true; return nil }); err != nil || !called {
		t.Fatalf("reconsent did not start: %v", err)
	}
	if err := r.GrantConsentAtGeneration(identity.WithUser(context.Background(), 702), 701, "v1", generation); !errors.Is(err, identity.ErrInvalidUser) {
		t.Fatal("other user accepted", err)
	}

	// A delayed old grant must wait for a concurrently committing withdrawal
	// and recheck the generation after acquiring the owner lock.
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT ai_consent_begin_withdrawal(701)`); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- r.GrantConsentAtGeneration(ctx, 701, "v1", generation) }()
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = <-result; !errors.Is(err, identity.ErrConsentRequired) {
		t.Fatalf("delayed grant: %v", err)
	}
	if done, err := r.finishConsentWithdrawal(ctx, 701); err != nil || !done {
		t.Fatalf("finish withdrawal: %v %v", done, err)
	}
	if err = r.GrantConsentAtGeneration(ctx, 701, "v1", generation+1); !errors.Is(err, identity.ErrConsentRequired) {
		t.Fatalf("grant prepared during pending: %v", err)
	}
	if err = r.GrantConsentAtGeneration(ctx, 701, "v1", generation+2); err != nil {
		t.Fatalf("fresh second reconsent: %v", err)
	}
}
