package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/shuichirohayafuji/spendable-today/server/internal/deletionledger"
	"github.com/shuichirohayafuji/spendable-today/server/internal/infrastructure/persistence/postgres"
)

// No test endpoint is accepted by the production binary. The integration
// harness owns these loopback-only, disposable containers and credentials.
func TestDeletionReplayLocal(t *testing.T) {
	endpoint, base := os.Getenv("ARRAN_DELETION_TEST_ENDPOINT"), os.Getenv("ARRAN_DELETION_TEST_PG")
	if endpoint == "" || base == "" {
		t.Skip("deletion-dynamo harness required")
	}
	if !regexp.MustCompile("^http://127[.]0[.]0[.]1:[1-9][0-9]{0,4}$").MatchString(endpoint) ||
		!regexp.MustCompile("^postgres://postgres:[0-9a-f]{48}@127[.]0[.]0[.]1:[1-9][0-9]{0,4}/$").MatchString(base) {
		t.Fatal("loopback required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := dynamodb.New(dynamodb.Options{Region: "ap-northeast-1", BaseEndpoint: &endpoint, RetryMaxAttempts: 1,
		HTTPClient: &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "local", SecretAccessKey: "local"}, nil
		})})
	id := os.Getenv("ARRAN_DELETION_TEST_ID")
	const table = "test-deletion-replay"
	_, err := client.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(table), BillingMode: types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: types.ScalarAttributeTypeS}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: types.KeyTypeRange}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = deletionledger.Initialize(ctx, client, table, id); err != nil {
		t.Fatal(err)
	}
	apply := func(name, head string, replay, wantOK bool) string {
		t.Helper()
		j, e := deletionledger.Open(ctx, client, table, id)
		if e != nil {
			t.Fatal(e)
		}
		defer func() {
			if j.Close() != nil {
				t.Error("unlock")
			}
		}()
		sealed := os.Getenv("ARRAN_DELETION_TEST_SEALED")
		if !replay && head == "" && !wantOK {
			for _, bad := range []string{"", "0000000000000000000000000000000000000000000000000000000000000000"} {
				if e = postgres.ApplyPreservedAccountDeletions(ctx, base+name+"?sslmode=disable", name, id, head, bad, false, j); e == nil || len(j.Owners()) != 0 {
					t.Fatal("unpreserved request applied")
				}
			}
			e = postgres.ApplyPreservedAccountDeletions(ctx, base+name+"?sslmode=disable", name, id, head, sealed, false, j)
			var failure interface{ SQLState() string }
			if !errors.As(e, &failure) || failure.SQLState() != "23503" {
				t.Fatal("expected deferred foreign key failure")
			}
		} else if !replay && head != "" {
			if !j.HasPrefix(1, j.Digest()) || j.HasPrefix(1, "unexpected") || j.HasPrefix(2, j.Digest()) {
				t.Fatal("prior head mismatch")
			}
			e = postgres.ApplyPreservedAccountDeletions(ctx, base+name+"?sslmode=disable", name, id, head, sealed, true, j)
		} else {
			e = postgres.ApplyAccountDeletions(ctx, base+name+"?sslmode=disable", name, id, head, os.Getenv("ARRAN_DELETION_TEST_TOKEN"), replay, j)
		}
		if (e == nil) != wantOK {
			t.Fatal("unexpected reconciliation result", name)
		}
		if len(j.Owners()) != 1 || j.Owners()[0] != os.Getenv("ARRAN_DELETION_TEST_OWNER") {
			t.Fatal("incorrect journal owners")
		}
		return j.Digest()
	}
	head := apply("arran_batch", "", false, false) // deferred DB commit failure
	db, err := sql.Open("pgx", base+"arran_batch?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var intact bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM users WHERE id=1)
 AND NOT EXISTS(SELECT FROM account_deletion_receipts)
 AND EXISTS(SELECT FROM account_deletion_binding WHERE applied_count=0)`).Scan(&intact); err != nil || !intact {
		t.Fatal("partial deletion after commit failure")
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE account_deletion_binding DROP CONSTRAINT interrupt_commit"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	apply("arran_batch", "wrong", false, false)
	if apply("arran_batch", head, false, true) != head {
		t.Fatal("record lost after commit failure")
	}
	if apply("arran_batch", "", false, true) != head {
		t.Fatal("duplicate deletion")
	}
	apply("arran_restore_dynamo", "", true, false)
	apply("arran_restore_dynamo", head, true, true)
	apply("arran_restore_dynamo", head, true, true)
}
