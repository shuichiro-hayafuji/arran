package deletionledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestHistoryMatchesPostgresAndRejectsCorruption(t *testing.T) {
	j := Journal{id: strings.Repeat("a", 32)}
	owner := strings.Repeat("b", 32)
	const genesis = "74ddc8d7fa1d060dcef54904d2b23aff151668b14cef62bcd94d5fd15be06649"
	const first = "fa4c34115513146660017ced96e985197ab21e83c79b329ed8531f4e3b19387c"
	if initial(j.id) != genesis || next(genesis, 1, owner) != first {
		t.Fatal("incompatible digest")
	}
	entry := func(n int, d string) item {
		i := key(j.pk(), entryKey(n))
		i["owner_id"], i["digest"] = str(owner), str(d)
		return i
	}
	for _, tc := range []struct {
		name  string
		rows  []item
		valid bool
	}{
		{"empty initialized", []item{j.head(0, genesis)}, true},
		{"one", []item{entry(1, first), j.head(1, first)}, true},
		{"no head", []item{entry(1, first)}, false},
		{"missing first", []item{j.head(1, first)}, false},
		{"gap", []item{entry(2, first), j.head(1, first)}, false},
		{"duplicate", []item{entry(1, first), entry(2, next(first, 2, owner)), j.head(2, next(first, 2, owner))}, false},
		{"trailing", []item{j.head(0, genesis), entry(1, first)}, false},
		{"tampered head", []item{entry(1, first), j.head(1, genesis)}, false},
		{"tampered chain", []item{entry(1, genesis), j.head(1, genesis)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := history{pk: j.pk(), digest: genesis, seen: map[string]bool{}}
			var err error
			for _, i := range tc.rows {
				if err = h.consume(i); err != nil {
					break
				}
			}
			if (err == nil && h.sealed) != tc.valid {
				t.Fatalf("unexpected verification result: %v", err)
			}
		})
	}
}

func TestDynamoLocalDeletionJournal(t *testing.T) {
	endpoint := os.Getenv("ARRAN_DELETION_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("requires DynamoDB Local")
	}
	if !regexp.MustCompile("^http://127[.]0[.]0[.]1:[1-9][0-9]{0,4}$").MatchString(endpoint) {
		t.Fatal("loopback endpoint required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := dynamodb.New(dynamodb.Options{
		Region: "ap-northeast-1", BaseEndpoint: &endpoint, RetryMaxAttempts: 1,
		HTTPClient: &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "local", SecretAccessKey: "local"}, nil
		}),
	})
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	table := "test-deletion-" + hex.EncodeToString(b[:])
	_, err := client.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: &table, BillingMode: types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: types.ScalarAttributeTypeS}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: types.KeyTypeRange}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := client.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: &table}); err != nil {
			t.Error(err)
		}
	}()
	id := strings.Repeat("a", 32)
	if _, err = Open(ctx, client, table, id); err == nil {
		t.Fatal("missing head accepted")
	}
	if err = Initialize(ctx, client, table, id); err != nil {
		t.Fatal(err)
	}
	if err = Initialize(ctx, client, table, id); err == nil {
		t.Fatal("reinitialized")
	}
	j, err := Open(ctx, client, table, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Open(ctx, client, table, id); err == nil {
		t.Fatal("overlapping sessions")
	}
	owners := make([]string, 103)
	for i := range owners {
		owners[i] = fmt.Sprintf("%032x", i+1)
	}
	if err = j.Append(ctx, append(slices.Clone(owners), "bad")); err == nil {
		t.Fatal("invalid owner accepted")
	}
	if len(j.Owners()) != 0 || j.Valid(ctx) != nil {
		t.Fatal("invalid batch changed journal")
	}
	if err = j.Append(ctx, owners); err != nil {
		t.Fatal(err)
	}
	if err = j.Append(ctx, owners); err != nil {
		t.Fatal(err)
	}
	digest := j.Digest()
	if err = j.Close(); err != nil {
		t.Fatal(err)
	}
	if j.Valid(ctx) == nil {
		t.Fatal("closed journal accepted")
	}
	j, err = Open(ctx, client, table, id)
	if err != nil {
		t.Fatal(err)
	}
	if j.Digest() != digest || !slices.Equal(owners, j.Owners()) {
		t.Fatal("durable state changed")
	}
	copyOfOwners := j.Owners()
	copyOfOwners[0] = ""
	if err = j.Valid(ctx); err != nil {
		t.Fatal("caller could mutate journal")
	}
	_, err = client.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &table, Key: key(j.pk(), entryKey(9))})
	if err != nil {
		t.Fatal(err)
	}
	if j.Valid(ctx) == nil || j.Append(ctx, owners) == nil {
		t.Fatal("missing entry accepted")
	}
	if err = j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = Open(ctx, client, table, id); err == nil {
		t.Fatal("damaged chain reopened")
	}
	id = strings.Repeat("b", 32)
	if err = Initialize(ctx, client, table, id); err != nil {
		t.Fatal(err)
	}
	j, err = Open(ctx, client, table, id)
	if err != nil {
		t.Fatal(err)
	}
	lock := j.lockKey()
	lock["token"] = str("other")
	if _, err = client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: lock}); err != nil {
		t.Fatal(err)
	}
	if j.Append(ctx, owners) == nil || j.Close() == nil {
		t.Fatal("lock loss ignored")
	}
	if _, err = Open(ctx, client, table, id); err == nil {
		t.Fatal("foreign lock removed")
	}
}
