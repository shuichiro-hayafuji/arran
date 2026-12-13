// This maintenance binary is intentionally separate from the public API.
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/app"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "init-dynamodb" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if os.Getenv("ARRAN_DELETION_JOURNAL_URL") != "dynamodb" || app.InitializeDeletionJournal(ctx, os.Getenv("ARRAN_DELETION_LEDGER_ID")) != nil {
			fmt.Fprintln(os.Stderr, "Journal initialization unconfirmed. Do not retry until verified.")
			os.Exit(1)
		}
		fmt.Println("Initialized empty deletion journal.")
		return
	}

	if len(os.Args) != 3 || (os.Args[1] != "batch" && os.Args[1] != "replay" && os.Args[1] != "recover") {
		fmt.Fprintln(os.Stderr, "usage: account-deletion init-dynamodb | batch|replay|recover expected_database")
		os.Exit(2)
	}
	if !run() {
		// Driver errors may contain credentials, account identifiers or SQL parameters.
		fmt.Fprintln(os.Stderr, "Deletion reconciliation unconfirmed. Keep runtime access blocked.")
		os.Exit(1)
	}
	fmt.Println("Deletion reconciliation committed. Runtime access remains blocked.")
}

func run() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	target, ledger := os.Getenv("ARRAN_DELETION_DATABASE_URL"), os.Getenv("ARRAN_DELETION_JOURNAL_URL")
	if target == "" || ledger == "" || target == ledger {
		return false
	}
	prior, err := strconv.Atoi(os.Getenv("ARRAN_DELETION_PRIOR_COUNT"))
	if os.Args[1] == "recover" && err != nil {
		return false
	}
	position, digest, err := app.RunAccountDeletion(ctx, target, ledger, os.Args[2], os.Getenv("ARRAN_DELETION_LEDGER_ID"), os.Getenv("ARRAN_DELETION_EXPECTED_HEAD"), os.Getenv("ARRAN_DELETION_RESTORE_TOKEN"), os.Args[1], prior, os.Getenv("ARRAN_DELETION_PRIOR_DIGEST"), os.Getenv("ARRAN_DELETION_SEALED_REQUESTS"))
	if err != nil {
		return false
	}
	if ledger == "dynamodb" {
		// Only the root-owned wrapper consumes this non-PII checkpoint.
		fmt.Printf("head %d %s\n", position, digest)
	}
	return true
}
