package deletionledger

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const tableName = "arran-production-deletion-journal"
const region = "ap-northeast-1"

var errAuthority = errors.New("deletion journal authority not confirmed")

type fixedSession struct{ credentials aws.Credentials }

func (f fixedSession) Retrieve(ctx context.Context) (aws.Credentials, error) {
	if ctx.Err() != nil || !time.Now().Before(f.credentials.Expires) {
		return aws.Credentials{}, errAuthority
	}
	return f.credentials, nil
}

type tokyoOnly struct{ next http.RoundTripper }

func (t tokyoOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r == nil || r.URL == nil || r.URL.Scheme != "https" || r.URL.Host != "dynamodb.ap-northeast-1.amazonaws.com" || r.URL.User != nil || (r.Host != "" && r.Host != r.URL.Host) {
		return nil, errAuthority
	}
	return t.next.RoundTrip(r)
}

func production(ctx context.Context) (*dynamodb.Client, error) {
	account, tableID := os.Getenv("ARRAN_DELETION_AWS_ACCOUNT"), os.Getenv("ARRAN_DELETION_TABLE_ID")
	expires, err := time.Parse(time.RFC3339, os.Getenv("AWS_CREDENTIAL_EXPIRATION"))
	c := aws.Credentials{AccessKeyID: os.Getenv("AWS_ACCESS_KEY_ID"), SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"), SessionToken: os.Getenv("AWS_SESSION_TOKEN"), CanExpire: true, Expires: expires}
	if err != nil || !expires.After(time.Now().Add(11*time.Minute)) || !c.HasKeys() || c.SessionToken == "" || !regexp.MustCompile("^[0-9]{12}$").MatchString(account) || tableID == "" {
		return nil, errAuthority
	}
	// No endpoint, proxy, credentials file, local test URL or refresh chain from the environment.
	transport := tokyoOnly{&http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}}
	cfg := aws.Config{Region: region, Credentials: fixedSession{c}, AccountIDEndpointMode: aws.AccountIDEndpointModeDisabled, HTTPClient: &http.Client{Timeout: 15 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return errAuthority }}}
	client := dynamodb.NewFromConfig(cfg)
	d, err := client.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(tableName)})
	if err != nil || d == nil || !verifiedTable(d.Table, account, tableID) {
		return nil, errAuthority
	}
	b, err := client.DescribeContinuousBackups(ctx, &dynamodb.DescribeContinuousBackupsInput{TableName: aws.String(tableName)})
	if err != nil || b == nil || b.ContinuousBackupsDescription == nil || b.ContinuousBackupsDescription.PointInTimeRecoveryDescription == nil || b.ContinuousBackupsDescription.PointInTimeRecoveryDescription.PointInTimeRecoveryStatus != types.PointInTimeRecoveryStatusEnabled {
		return nil, errAuthority
	}
	return client, nil
}
func verifiedTable(t *types.TableDescription, account, id string) bool {
	if t == nil || aws.ToString(t.TableArn) != "arn:aws:dynamodb:"+region+":"+account+":table/"+tableName || aws.ToString(t.TableId) != id || !aws.ToBool(t.DeletionProtectionEnabled) || t.TableStatus != types.TableStatusActive || len(t.KeySchema) != 2 || len(t.AttributeDefinitions) != 2 || len(t.Replicas) != 0 || t.BillingModeSummary == nil || t.BillingModeSummary.BillingMode != types.BillingModePayPerRequest {
		return false
	}
	for _, a := range t.AttributeDefinitions {
		if a.AttributeType != types.ScalarAttributeTypeS {
			return false
		}
	}
	return aws.ToString(t.KeySchema[0].AttributeName) == "pk" && t.KeySchema[0].KeyType == types.KeyTypeHash && aws.ToString(t.KeySchema[1].AttributeName) == "sk" && t.KeySchema[1].KeyType == types.KeyTypeRange
}

// CheckProduction verifies configuration and the deletion table before the
// independent consent lease is taken. OpenProduction checks them again.
func CheckProduction(ctx context.Context) error {
	_, err := production(ctx)
	return err
}

func OpenProduction(ctx context.Context, id string) (*Journal, error) {
	c, e := production(ctx)
	if e != nil {
		return nil, e
	}
	return Open(ctx, c, tableName, id)
}
func InitializeProduction(ctx context.Context, id string) error {
	c, e := production(ctx)
	if e != nil {
		return e
	}
	return Initialize(ctx, c, tableName, id)
}
