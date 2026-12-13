package app

import (
	"context"

	"github.com/shuichirohayafuji/spendable-today/server/internal/infrastructure/persistence/postgres"
)

// RunAccountDeletion is composed exclusively for the offline maintenance command.
func RunAccountDeletion(ctx context.Context, target, ledger, name, id, head, token string, replay bool) error {
	return postgres.ReconcileAccountDeletions(ctx, target, ledger, name, id, head, token, replay)
}
