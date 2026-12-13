package deletionledger

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestProductionTableIdentity(t *testing.T) {
	const account = "123456789012"
	table := &types.TableDescription{TableArn: aws.String("arn:aws:dynamodb:ap-northeast-1:" + account + ":table/" + tableName), TableId: aws.String("expected"), DeletionProtectionEnabled: aws.Bool(true), TableStatus: types.TableStatusActive,
		BillingModeSummary:   &types.BillingModeSummary{BillingMode: types.BillingModePayPerRequest},
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: types.ScalarAttributeTypeS}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: types.KeyTypeRange}}}
	if !verifiedTable(table, account, "expected") || verifiedTable(table, account, "replaced") || verifiedTable(table, "111111111111", "expected") {
		t.Fatal("table identity not pinned")
	}
	table.DeletionProtectionEnabled = aws.Bool(false)
	if verifiedTable(table, account, "expected") {
		t.Fatal("accepted unprotected table")
	}
}

func TestProductionNeverUsesEmulatorOrExpiredSession(t *testing.T) {
	for _, url := range []string{"http://127.0.0.1:8000", "https://dynamodb.us-west-2.amazonaws.com", "https://dynamodb.ap-northeast-1.amazonaws.com.invalid"} {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = (tokyoOnly{}).RoundTrip(req); err == nil {
			t.Fatal("unexpected endpoint accepted")
		}
	}
	expired := fixedSession{aws.Credentials{Expires: time.Now().Add(-time.Second)}}
	if _, err := expired.Retrieve(context.Background()); err == nil {
		t.Fatal("expired session accepted")
	}
	t.Setenv("AWS_SESSION_TOKEN", "")
	if _, err := production(context.Background()); err == nil {
		t.Fatal("missing short-lived credentials accepted")
	}
}
