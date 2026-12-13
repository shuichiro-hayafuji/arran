package app

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/shuichirohayafuji/spendable-today/server/internal/deletionledger"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidencebridge"
	"github.com/shuichirohayafuji/spendable-today/server/internal/infrastructure/persistence/postgres"
)

// RestoreWithdrawal runs only against a closed candidate, never from New.
// An error after acquisition intentionally retains the non-expiring lease.
func RestoreWithdrawal(ctx context.Context, databaseURL, journalURL string, manifest io.Reader, pin string, credentials io.Reader) error {
	fail := errors.New("recovery unconfirmed; keep database isolated and inspect lease before retry")
	if databaseURL == "" || journalURL == "" || databaseURL == journalURL || manifest == nil || credentials == nil {
		return fail
	}
	if journalURL != "dynamodb" && !strings.HasPrefix(journalURL, "postgres://") && !strings.HasPrefix(journalURL, "postgresql://") {
		return fail
	}
	var deletionKey string
	if journalURL == "dynamodb" {
		deletionKey = os.Getenv("AWS_ACCESS_KEY_ID")
	}
	preflight := func(m evidencebridge.RecoveryManifest) error {
		if postgres.CheckRecoveryCandidate(ctx, databaseURL, m) != nil {
			return fail
		}
		if journalURL == "dynamodb" {
			if m.DeletionLedgerID != os.Getenv("ARRAN_DELETION_LEDGER_ID") || m.TableID == os.Getenv("ARRAN_DELETION_TABLE_ID") || deletionledger.CheckProduction(ctx) != nil {
				return fail
			}
		}
		return nil
	}
	source, err := evidencebridge.OpenRecovery(ctx, manifest, pin, credentials, deletionKey, preflight)
	if err != nil {
		return fail
	}
	if journalURL == "dynamodb" {
		m, err := source.Inspect(ctx)
		if err != nil || m.DeletionLedgerID != os.Getenv("ARRAN_DELETION_LEDGER_ID") || m.TableID == os.Getenv("ARRAN_DELETION_TABLE_ID") {
			return fail
		}
		journal, err := deletionledger.OpenProduction(ctx, m.DeletionLedgerID)
		if err != nil || postgres.ApplyRecoveryWithJournal(ctx, databaseURL, source, m, journal) != nil || journal.Close() != nil || source.Release(ctx) != nil {
			return fail
		}
		return nil
	}
	if postgres.ApplyIsolatedRecovery(ctx, databaseURL, journalURL, source) != nil || source.Release(ctx) != nil {
		return fail
	}
	return nil
}
