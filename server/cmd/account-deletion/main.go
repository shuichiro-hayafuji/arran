// This maintenance binary is intentionally separate from the public API.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/app"
)

func main() {
	if len(os.Args) != 3 || (os.Args[1] != "batch" && os.Args[1] != "replay") {
		fmt.Fprintln(os.Stderr, "usage: account-deletion batch|replay expected_database")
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
	return app.RunAccountDeletion(ctx, target, ledger, os.Args[2], os.Getenv("ARRAN_DELETION_LEDGER_ID"), os.Getenv("ARRAN_DELETION_EXPECTED_HEAD"), os.Getenv("ARRAN_DELETION_RESTORE_TOKEN"), os.Args[1] == "replay") == nil
}
