//go:build evidence_test

package evidenceauthority

import "context"

// OpenForTest permits fake clients only in the explicit test build.
// Production builds and product code must never use this entry.
func OpenForTest(ctx context.Context, db DB, identity Identity, c Config) (*Authority, error) {
	return openInjected(ctx, db, identity, c)
}
