package app

import (
	"context"
	"errors"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidencebridge"
	"github.com/shuichirohayafuji/spendable-today/server/internal/infrastructure/persistence/postgres"
	"io"
)

// RestoreWithdrawal runs only against a closed candidate, never from New.
// An error after acquisition intentionally retains the non-expiring lease.
func RestoreWithdrawal(ctx context.Context, databaseURL, journalURL string, manifest io.Reader, pin string, credentials io.Reader) error {
	fail := errors.New("recovery unconfirmed; keep database isolated and inspect lease before retry")
	if databaseURL == "" || journalURL == "" || databaseURL == journalURL || manifest == nil || credentials == nil {
		return fail
	}
	source, err := evidencebridge.OpenRecovery(ctx, manifest, pin, credentials)
	if err != nil {
		return fail
	}
	if postgres.ApplyIsolatedRecovery(ctx, databaseURL, journalURL, source) != nil || source.Release(ctx) != nil {
		return fail
	}
	return nil
}
