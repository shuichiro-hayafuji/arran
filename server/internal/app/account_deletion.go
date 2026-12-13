package app

import (
	"context"
	"errors"
	"strings"

	"github.com/shuichirohayafuji/spendable-today/server/internal/deletionledger"
	"github.com/shuichirohayafuji/spendable-today/server/internal/infrastructure/persistence/postgres"
)

// RunAccountDeletion is composed exclusively for the offline maintenance command.
func RunAccountDeletion(ctx context.Context, target, ledger, name, id, head, token, mode string, priorCount int, priorDigest, sealed string) (position int, digest string, result error) {
	if mode != "batch" && mode != "replay" && mode != "recover" {
		return 0, "", errors.New("unsupported operation")
	}
	replay := mode == "replay"
	if mode == "recover" && (ledger != "dynamodb" || name != "arran") {
		return 0, "", errors.New("unsupported recovery target")
	}
	if ledger == "dynamodb" {
		j, err := deletionledger.OpenProduction(ctx, id)
		if err != nil {
			return 0, "", err
		}
		defer func() { result = errors.Join(result, j.Close()) }()
		// Bind both production commands to the last independently saved head.
		// After partial progress, require operator reconciliation before retry.
		if head != j.Digest() {
			return 0, "", errors.New("independent head mismatch")
		}
		if replay {
			err = postgres.ApplyAccountDeletions(ctx, target, name, id, head, token, true, j)
		} else {
			if mode == "recover" && !j.HasPrefix(priorCount, priorDigest) {
				return 0, "", errors.New("prior head mismatch")
			}
			err = postgres.ApplyPreservedAccountDeletions(ctx, target, name, id, head, sealed, mode == "recover", j)
		}
		if err != nil {
			return 0, "", err
		}
		return len(j.Owners()), j.Digest(), nil
	}
	if !strings.HasPrefix(ledger, "postgresql://") && !strings.HasPrefix(ledger, "postgres://") {
		return 0, "", errors.New("unsupported journal")
	}

	return 0, "", postgres.ReconcileAccountDeletions(ctx, target, ledger, name, id, head, token, replay)
}

// Initialization is deliberately separate from replay and the daily job.
func InitializeDeletionJournal(ctx context.Context, id string) error {
	return deletionledger.InitializeProduction(ctx, id)
}
