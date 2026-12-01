package evidenceauthority

import (
	"context"
	"crypto/tls"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// fixedCredentials never refreshes or switches principals. Authority must be
// discarded and reconstructed before the supplied session expires.
type fixedCredentials struct{ value aws.Credentials }

func (p fixedCredentials) Retrieve(ctx context.Context) (aws.Credentials, error) {
	if ctx.Err() != nil || !p.value.CanExpire || p.value.Expires.IsZero() || !p.value.Expires.After(time.Now()) {
		return aws.Credentials{}, ErrUnconfirmed
	}
	return p.value, nil
}

type fixedTransport struct {
	region string
	next   http.RoundTripper
}

func (t fixedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r == nil || r.URL == nil || r.URL.Scheme != "https" || r.URL.User != nil || r.URL.Fragment != "" || (r.URL.Host != "sts."+t.region+".amazonaws.com" && r.URL.Host != "dynamodb."+t.region+".amazonaws.com") || (r.Host != "" && r.Host != r.URL.Host) || t.next == nil {
		return nil, ErrUnconfirmed
	}
	return t.next.RoundTrip(r)
}
func rejectEndpointEnvironment() error {
	for _, item := range os.Environ() {
		key, value, ok := strings.Cut(item, "=")
		if ok && value != "" && (key == "AWS_ENDPOINT_URL" || strings.HasPrefix(key, "AWS_ENDPOINT_URL_") || key == "AWS_USE_FIPS_ENDPOINT" || key == "AWS_USE_DUALSTACK_ENDPOINT") {
			return ErrUnconfirmed
		}
	}
	return nil
}
func fixedAWSConfig(ctx context.Context, c Config, source aws.CredentialsProvider) (aws.Config, error) {
	// This application is deployed only in Tokyo; SDK defaults and overrides are
	// not read from environment or shared AWS config files.
	if !validConfig(c) || c.Region != "ap-northeast-1" || source == nil || rejectEndpointEnvironment() != nil {
		return aws.Config{}, ErrUnconfirmed
	}
	credentials, err := source.Retrieve(ctx)
	if err != nil || !credentials.HasKeys() || credentials.SessionToken == "" || !credentials.CanExpire || credentials.Expires.IsZero() || !credentials.Expires.After(time.Now()) || (credentials.AccountID != "" && credentials.AccountID != c.Account) {
		return aws.Config{}, ErrUnconfirmed
	}
	cached := aws.NewCredentialsCache(fixedCredentials{value: credentials})
	transport := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
	httpClient := &http.Client{Transport: fixedTransport{region: c.Region, next: transport}, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return ErrUnconfirmed }}
	return aws.Config{Region: c.Region, Credentials: cached, HTTPClient: httpClient, AccountIDEndpointMode: aws.AccountIDEndpointModeDisabled}, nil
}

// OpenAWS creates STS and DynamoDB clients from one fixed short-lived session.
// It does not establish table immutability, writer exclusion, endpoint DNS/CA
// integrity or permission to use the candidate in production. There is no
// refresh: callers must stop and reconstruct before the session expires.
func OpenAWS(ctx context.Context, c Config, source aws.CredentialsProvider) (*Authority, error) {
	cfg, err := fixedAWSConfig(ctx, c, source)
	if err != nil {
		return nil, ErrUnconfirmed
	}
	return openInjected(ctx, dynamodb.NewFromConfig(cfg), sts.NewFromConfig(cfg), c)
}
