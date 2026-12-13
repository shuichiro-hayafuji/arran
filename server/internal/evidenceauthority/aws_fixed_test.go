package evidenceauthority

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

type testCredentials struct {
	value aws.Credentials
	calls int
	err   error
}

func (p *testCredentials) Retrieve(context.Context) (aws.Credentials, error) {
	p.calls++
	return p.value, p.err
}

type testRoundTrip func(*http.Request) (*http.Response, error)

func (f testRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestFixedAWSConfigSharedSessionAndEndpoints(t *testing.T) {
	ctx := context.Background()
	c := Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "table-identity", LedgerID: "0123456789abcdef0123456789abcdef", PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	p := &testCredentials{value: aws.Credentials{AccessKeyID: "fixture", SecretAccessKey: "fixture", SessionToken: "fixture", CanExpire: true, Expires: time.Now().Add(time.Hour), AccountID: c.Account}}
	cfg, err := fixedAWSConfig(ctx, c, p)
	if err != nil {
		t.Fatal(err)
	}
	if p.calls != 1 {
		t.Fatal("credential provider not sampled once")
	}
	a, b := dynamodb.NewFromConfig(cfg).Options(), sts.NewFromConfig(cfg).Options()
	if a.Region != c.Region || b.Region != c.Region || a.Credentials != b.Credentials || a.Credentials != cfg.Credentials || a.HTTPClient != b.HTTPClient || a.HTTPClient != cfg.HTTPClient || a.BaseEndpoint != nil || b.BaseEndpoint != nil {
		t.Fatal("clients do not share fixed config")
	}
	got, err := a.Credentials.Retrieve(ctx)
	if err != nil || got.AccessKeyID != "fixture" {
		t.Fatal("fixed credentials unavailable")
	}
	p.value.AccessKeyID = "changed"
	again, err := b.Credentials.Retrieve(ctx)
	if err != nil || again.AccessKeyID != "fixture" || p.calls != 1 {
		t.Fatal("provider changed fixed session")
	}
	client, ok := cfg.HTTPClient.(*http.Client)
	if !ok || client.CheckRedirect == nil {
		t.Fatal("missing fixed transport")
	}
	tr, ok := client.Transport.(fixedTransport)
	if !ok || tr.region != c.Region {
		t.Fatal("missing endpoint boundary")
	}
	base, ok := tr.next.(*http.Transport)
	if !ok || base.Proxy != nil || base.TLSClientConfig == nil || base.TLSClientConfig.MinVersion < 0x0303 {
		t.Fatal("transport allows proxy or old TLS")
	}
	if err := client.CheckRedirect(nil, nil); err == nil {
		t.Fatal("redirect accepted")
	}
	count := 0
	guard := fixedTransport{region: c.Region, next: testRoundTrip(func(r *http.Request) (*http.Response, error) {
		count++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	for _, raw := range []string{"http://sts.ap-northeast-1.amazonaws.com/", "https://sts.ap-northeast-1.amazonaws.com.evil.invalid/", "https://sts.ap-northeast-1.amazonaws.com:443/", "https://dynamodb.us-east-1.amazonaws.com/", "https://user@sts.ap-northeast-1.amazonaws.com/"} {
		r, err := http.NewRequest("POST", raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = guard.RoundTrip(r); err == nil {
			t.Fatalf("override accepted: %s", raw)
		}
	}
	for _, raw := range []string{"https://sts.ap-northeast-1.amazonaws.com/", "https://dynamodb.ap-northeast-1.amazonaws.com/"} {
		r, _ := http.NewRequest("POST", raw, nil)
		if _, err = guard.RoundTrip(r); err != nil {
			t.Fatal("valid AWS host rejected", err)
		}
	}
	if count != 2 {
		t.Fatal("unexpected transport call")
	}
}
func TestFixedAWSConfigRejectsUncertainInputs(t *testing.T) {
	ctx := context.Background()
	c := Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "table-identity", LedgerID: "0123456789abcdef0123456789abcdef", PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	valid := aws.Credentials{AccessKeyID: "fixture", SecretAccessKey: "fixture", SessionToken: "fixture", CanExpire: true, Expires: time.Now().Add(time.Hour)}
	for _, change := range []func(*aws.Credentials){func(v *aws.Credentials) { v.CanExpire = false }, func(v *aws.Credentials) { v.Expires = time.Time{} }, func(v *aws.Credentials) { v.Expires = time.Now().Add(-time.Second) }, func(v *aws.Credentials) { v.SessionToken = "" }, func(v *aws.Credentials) { v.AccountID = "000000000000" }} {
		v := valid
		change(&v)
		if _, err := fixedAWSConfig(ctx, c, &testCredentials{value: v}); err == nil {
			t.Fatal("invalid session accepted")
		}
	}
	if _, err := fixedAWSConfig(ctx, c, &testCredentials{err: errors.New("provider failed")}); err == nil {
		t.Fatal("failed provider accepted")
	}
	p := fixedCredentials{value: valid}
	p.value.Expires = time.Now().Add(-time.Second)
	if _, err := p.Retrieve(ctx); err == nil {
		t.Fatal("expired session refreshed")
	}
	c.Region = "us-east-1"
	if _, err := fixedAWSConfig(ctx, c, &testCredentials{value: valid}); err == nil {
		t.Fatal("other region accepted")
	}
	c.Region = "ap-northeast-1"
	t.Setenv("AWS_ENDPOINT_URL_STS", "https://attacker.invalid")
	if _, err := fixedAWSConfig(ctx, c, &testCredentials{value: valid}); err == nil {
		t.Fatal("endpoint override accepted")
	}
}

// The tagged fake constructor must not enter a normal production package.
func TestDefaultBuildExcludesTestOnlyConstructor(t *testing.T) {
	list := func(goenv string, tags ...string) string {
		t.Helper()
		args := []string{"list", "-f", "{{.GoFiles}}"}
		args = append(args, tags...)
		args = append(args, ".")
		cmd := exec.Command("go", args...)
		cmd.Env = append(os.Environ(), "GOFLAGS=", "GOENV="+goenv)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list: %v", err)
		}
		return string(out)
	}
	if got := list("off"); strings.Contains(got, "open_test_support.go") {
		t.Fatal("test-only constructor in default build")
	}
	if got := list("off", "-tags=evidence_test"); !strings.Contains(got, "open_test_support.go") {
		t.Fatal("tagged tests lost their fake constructor")
	}
	goenv := filepath.Join(t.TempDir(), "go-env")
	if err := os.WriteFile(goenv, []byte("GOFLAGS=-tags=evidence_test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := list(goenv); !strings.Contains(got, "open_test_support.go") {
		t.Fatal("fixture did not apply persisted GOFLAGS")
	}
	if got := list("off"); strings.Contains(got, "open_test_support.go") {
		t.Fatal("GOENV=off did not isolate production build")
	}
}

func TestFixedAWSConfigSDKDescribeUsesRegionalEndpoint(t *testing.T) {
	t.Setenv("AWS_ACCOUNT_ID_ENDPOINT_MODE", "required")
	t.Setenv("AWS_REGION", "us-east-1")
	ctx := context.Background()
	c := Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "table-identity", LedgerID: "0123456789abcdef0123456789abcdef", PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	p := &testCredentials{value: aws.Credentials{AccessKeyID: "fixture", SecretAccessKey: "fixture", SessionToken: "fixture", CanExpire: true, Expires: time.Now().Add(time.Hour), AccountID: c.Account}}
	cfg, err := fixedAWSConfig(ctx, c, p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountIDEndpointMode != aws.AccountIDEndpointModeDisabled {
		t.Fatal("account-based endpoint not disabled")
	}
	original := cfg.HTTPClient.(*http.Client)
	guard := original.Transport.(fixedTransport)
	var host string
	guard.next = testRoundTrip(func(r *http.Request) (*http.Response, error) {
		host = r.URL.Host
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/x-amz-json-1.0"}}, Body: io.NopCloser(strings.NewReader(`{"Table":{"TableName":"evidence"}}`)), Request: r}, nil
	})
	client := *original
	client.Transport = guard
	cfg.HTTPClient = &client
	if _, err = dynamodb.NewFromConfig(cfg).DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(c.Table)}); err != nil {
		t.Fatal("offline SDK describe", err)
	}
	if host != "dynamodb.ap-northeast-1.amazonaws.com" {
		t.Fatalf("unexpected SDK endpoint %q", host)
	}
	guard.next = testRoundTrip(func(r *http.Request) (*http.Response, error) {
		host = r.URL.Host
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/xml"}}, Body: io.NopCloser(strings.NewReader(`<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:iam::123456789012:user/fixture</Arn><UserId>fixture</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)), Request: r}, nil
	})
	client.Transport = guard
	identity, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil || identity.Account == nil || *identity.Account != c.Account || host != "sts.ap-northeast-1.amazonaws.com" {
		t.Fatalf("offline SDK identity endpoint %q: %v", host, err)
	}
}
