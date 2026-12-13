package app

import (
	"context"
	"errors"
	"strings"

	"github.com/shuichirohayafuji/spendable-today/server/internal/deletionledger"
	"github.com/shuichirohayafuji/spendable-today/server/internal/infrastructure/persistence/postgres"
)

// RunAccountDeletion is composed exclusively for the offline maintenance command.
func RunAccountDeletion(ctx context.Context, target, ledger, name, id, head, token string, replay bool) (result error) {
	if ledger == "dynamodb" {
		j, err := deletionledger.OpenProduction(ctx, id)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, j.Close()) }()
		return postgres.ApplyAccountDeletions(ctx, target, name, id, head, token, replay, j)
	}
	if !strings.HasPrefix(ledger, "postgresql://") && !strings.HasPrefix(ledger, "postgres://") {
		return errors.New("unsupported journal")
	}

	return postgres.ReconcileAccountDeletions(ctx, target, ledger, name, id, head, token, replay)
}

// Initialization is deliberately separate from replay and the daily job.
func InitializeDeletionJournal(ctx context.Context, id string) error {
	return deletionledger.InitializeProduction(ctx, id)
}
