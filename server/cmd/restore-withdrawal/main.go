package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/app"
)

func main() {
	if !run() {
		fmt.Fprintln(os.Stderr, "Recovery unconfirmed. Keep the candidate offline and inspect the lease.")
		os.Exit(1)
	}
	fmt.Println("Candidate reconciled offline. Runtime access and publication remain disabled.")
}

func run() bool {
	if len(os.Args) != 2 {
		return false
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		return false
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	return app.RestoreWithdrawal(ctx, os.Getenv("ARRAN_RESTORE_DATABASE_URL"), os.Getenv("ARRAN_DELETION_JOURNAL_URL"), f, os.Getenv("ARRAN_RESTORE_MANIFEST_SHA256"), os.Stdin) == nil
}
