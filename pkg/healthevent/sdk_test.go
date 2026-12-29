package healthevent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

// These tests run the real SDK client (signing, retries, JSON parsing)
// against a local stand-in for the AWS Health (JSON 1.1) and STS (query) APIs.

type awsRequest struct {
	target string // X-Amz-Target of a JSON request
	body   map[string]interface{}
	form   url.Values // form of a query (STS) request
	auth   string
}

type awsStub struct {
	mu       sync.Mutex
	requests []awsRequest
	handle   func(n int, req awsRequest) (status int, errorType, body string)
}

func (s *awsStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	req := awsRequest{target: r.Header.Get("X-Amz-Target"), auth: r.Header.Get("Authorization")}
	if req.target != "" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		_ = dec.Decode(&req.body)
	} else {
		req.form, _ = url.ParseQuery(string(raw))
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	n := len(s.requests)
	s.mu.Unlock()
	status, errorType, body := s.handle(n, req)
	if req.target != "" {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	} else {
		w.Header().Set("Content-Type", "text/xml")
	}
	if errorType != "" {
		w.Header().Set("X-Amzn-ErrorType", errorType)
	}
	w.WriteHeader(status)
	io.WriteString(w, body)
}

func (s *awsStub) operations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.requests {
		if r.target != "" {
			out = append(out, r.target)
		} else {
			out = append(out, r.form.Get("Action"))
		}
	}
	return out
}

// isolateAWSEnv keeps the developer's AWS profile, keys and IMDS out of the test.
func isolateAWSEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_HEALTH", "AWS_ENDPOINT_URL_STS", "AWS_MAX_ATTEMPTS", "AWS_RETRY_MODE"} {
		t.Setenv(key, "")
	}
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

func stubFactory(endpoint string) *awsClientFactory {
	return &awsClientFactory{loadOptions: []func(*awsconfig.LoadOptions) error{
		awsconfig.WithBaseEndpoint(endpoint),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("AKIDBASECHAIN", "base-secret", "")),
	}}
}

const describeEventsTarget = "AWSHealth_20160804.DescribeEvents"

// Timestamps are epoch seconds with milliseconds, as AWS Health sends them.
const describeEventsPage1 = `{"nextToken":"page-2","events":[{
  "arn":"arn:aws:health:ap-northeast-2::event/EC2/AWS_EC2_OPERATIONAL_ISSUE/AWS_EC2_OPERATIONAL_ISSUE_EXAMPLE",
  "service":"EC2","region":"ap-northeast-2","availabilityZone":"ap-northeast-2a",
  "eventScopeCode":"PUBLIC","eventTypeCategory":"issue","eventTypeCode":"AWS_EC2_OPERATIONAL_ISSUE",
  "statusCode":"closed","startTime":1795564800.0,"endTime":1795575000.5,"lastUpdatedTime":1795575481.123,
  "actionability":"INFORMATIONAL","personas":["OPERATIONS"]}]}`

const describeEventsPage2 = `{"events":[{
  "arn":"arn:aws:health:ap-northeast-2::event/RDS/AWS_RDS_MAINTENANCE_SCHEDULED/AWS_RDS_MAINTENANCE_SCHEDULED_EXAMPLE",
  "service":"RDS","region":"ap-northeast-2","eventScopeCode":"ACCOUNT_SPECIFIC","eventTypeCategory":"scheduledChange",
  "eventTypeCode":"AWS_RDS_MAINTENANCE_SCHEDULED","statusCode":"upcoming","lastUpdatedTime":1795575300}]}`

func jsonError(code string) string {
	return fmt.Sprintf(`{"__type":%q,"message":"%s from the test (account 111122223333)"}`, code, code)
}

func TestSDKClientRetriesThrottlingAndFollowsNextToken(t *testing.T) {
	isolateAWSEnv(t)
	stub := &awsStub{handle: func(n int, _ awsRequest) (int, string, string) {
		switch n {
		case 1:
			return http.StatusBadRequest, "ThrottlingException", jsonError("ThrottlingException")
		case 2:
			return http.StatusOK, "", describeEventsPage1
		default:
			return http.StatusOK, "", describeEventsPage2
		}
	}}
	server := httptest.NewServer(stub)
	defer server.Close()

	api, err := stubFactory(server.URL).Client(context.Background(), testConfig(t), "us-east-2")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 25, 2, 47, 0, 0, time.UTC)
	end := time.Date(2026, 11, 25, 2, 57, 0, 500_000_000, time.UTC)
	events, pages, err := fetchWindow(context.Background(), api, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || pages != 2 {
		t.Fatalf("%d events in %d pages", len(events), pages)
	}
	if got := stub.operations(); !reflect.DeepEqual(got, []string{describeEventsTarget, describeEventsTarget, describeEventsTarget}) {
		t.Fatalf("requests %v, want the throttled call retried", got)
	}
	// Only lastUpdatedTimes {from, to} (epoch seconds) and the page size.
	first, third := stub.requests[0].body, stub.requests[2].body
	wantFirst := `{"filter":{"lastUpdatedTimes":[{"from":1795574820,"to":1795575420.5}]},"maxResults":100}`
	if got, _ := json.Marshal(first); string(got) != wantFirst {
		t.Fatalf("first request body %s, want %s", got, wantFirst)
	}
	if third["nextToken"] != "page-2" {
		t.Fatalf("second page requested with %v", third)
	}
	if auth := stub.requests[0].auth; !strings.Contains(auth, "Credential=AKIDBASECHAIN/") || !strings.Contains(auth, "/us-east-2/health/aws4_request") {
		t.Fatalf("request not signed for health in the endpoint region: %q", auth)
	}

	p := EventToPack(events[0], "aws.health", t0)
	want := []kv{
		{"arn", "arn:aws:health:ap-northeast-2::event/EC2/AWS_EC2_OPERATIONAL_ISSUE/AWS_EC2_OPERATIONAL_ISSUE_EXAMPLE"},
		{"service", "EC2"}, {"region", "ap-northeast-2"}, {"availabilityZone", "ap-northeast-2a"},
		{"eventScopeCode", "PUBLIC"}, {"eventTypeCategory", "issue"}, {"eventTypeCode", "AWS_EC2_OPERATIONAL_ISSUE"},
		{"statusCode", "closed"}, {"agency", "aws.health"},
	}
	if got := ordered(t, p.Tags); !reflect.DeepEqual(got, want) || p.Time != 1795575481123 {
		t.Fatalf("pack from parsed JSON: time %d tags %v", p.Time, got)
	}
	wantFields := []kv{{"start", int64(1795564800000)}, {"end", int64(1795575000500)}, {"lastUpdatedTime", int64(1795575481123)}}
	if got := ordered(t, p.Data); !reflect.DeepEqual(got, wantFields) {
		t.Fatalf("fields %v, want %v", got, wantFields)
	}
	second := EventToPack(events[1], "aws.health", t0)
	if second.Tags.GetString("availabilityZone") != "" || second.Data.Size() != 1 || second.Data.GetLong("lastUpdatedTime") != 1795575300000 {
		t.Fatalf("second pack tags %v fields %v", second.Tags, second.Data)
	}
}

func TestSDKSubscriptionRequiredIsReportedWithoutRetry(t *testing.T) {
	isolateAWSEnv(t)
	stub := &awsStub{handle: func(int, awsRequest) (int, string, string) {
		return http.StatusBadRequest, "SubscriptionRequiredException", jsonError("SubscriptionRequiredException")
	}}
	server := httptest.NewServer(stub)
	defer server.Close()

	api, err := stubFactory(server.URL).Client(context.Background(), testConfig(t), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = fetchWindow(context.Background(), api, t0.Add(-time.Minute), t0)
	if classify(err) != classSubscription {
		t.Fatalf("classify(%v) = %s", err, classify(err))
	}
	if n := len(stub.operations()); n != 1 {
		t.Fatalf("SubscriptionRequiredException retried: %d requests", n)
	}
}

func TestSDKAssumeRoleSendsSessionNameAndExternalID(t *testing.T) {
	isolateAWSEnv(t)
	stub := &awsStub{handle: func(_ int, req awsRequest) (int, string, string) {
		if req.form.Get("Action") == "AssumeRole" {
			return http.StatusOK, "", `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>TESTASSUMEDKEYID</AccessKeyId>
      <SecretAccessKey>assumed-secret</SecretAccessKey>
      <SessionToken>assumed-token</SessionToken>
      <Expiration>2099-01-01T00:00:00Z</Expiration>
    </Credentials>
    <AssumedRoleUser>
      <AssumedRoleId>AROATEST:whatap-openagent-health-events</AssumedRoleId>
      <Arn>arn:aws:sts::111122223333:assumed-role/WhatapHealthEvents/whatap-openagent-health-events</Arn>
    </AssumedRoleUser>
  </AssumeRoleResult>
  <ResponseMetadata><RequestId>req-sts</RequestId></ResponseMetadata>
</AssumeRoleResponse>`
		}
		return http.StatusOK, "", `{"events":[]}`
	}}
	server := httptest.NewServer(stub)
	defer server.Close()

	cfg := testConfig(t)
	cfg.RoleARN = "arn:aws:iam::111122223333:role/WhatapHealthEvents"
	cfg.ExternalID = "example-external-id"
	api, err := stubFactory(server.URL).Client(context.Background(), cfg, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fetchWindow(context.Background(), api, t0.Add(-time.Minute), t0); err != nil {
		t.Fatal(err)
	}
	if got := stub.operations(); !reflect.DeepEqual(got, []string{"AssumeRole", describeEventsTarget}) {
		t.Fatalf("requests %v", got)
	}
	assume := stub.requests[0]
	if assume.form.Get("RoleArn") != cfg.RoleARN || assume.form.Get("RoleSessionName") != SessionName || assume.form.Get("ExternalId") != "example-external-id" {
		t.Fatalf("AssumeRole form %v", assume.form)
	}
	if !strings.Contains(assume.auth, "Credential=AKIDBASECHAIN/") || !strings.Contains(assume.auth, "/us-east-1/sts/aws4_request") {
		t.Fatalf("AssumeRole must be signed by the default chain in the endpoint region: %q", assume.auth)
	}
	if describe := stub.requests[1]; !strings.Contains(describe.auth, "Credential=TESTASSUMEDKEYID/") {
		t.Fatalf("DescribeEvents not signed with the assumed role: %q", describe.auth)
	}
}

func TestFactoryReusesClientAndRebuildsForAnotherRegionOrRole(t *testing.T) {
	isolateAWSEnv(t)
	f := stubFactory("http://127.0.0.1:1")
	cfg := testConfig(t)
	a1, _ := f.Client(context.Background(), cfg, "us-east-1")
	a2, _ := f.Client(context.Background(), cfg, "us-east-1")
	if a1 == nil || a1 != a2 {
		t.Fatal("want the client reused while nothing changes")
	}
	b, _ := f.Client(context.Background(), cfg, "us-east-2")
	if b == a1 {
		t.Fatal("a new active region must get a new client")
	}
	cfg.RoleARN = "arn:aws:iam::111122223333:role/Other"
	c, _ := f.Client(context.Background(), cfg, "us-east-2")
	if c == b {
		t.Fatal("a new role must get a new client")
	}
	f.InvalidateCredentials(cfg) // must not panic for either credential type
	if _, ok := f.base.Credentials.(*aws.CredentialsCache); !ok {
		t.Fatalf("assumed-role credentials are not cached: %T", f.base.Credentials)
	}
	(&awsClientFactory{}).InvalidateCredentials(cfg) // nothing built yet
}
