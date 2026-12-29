package healthevent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/health/types"
)

const dryRunConfig = `features:
  openAgent:
    enabled: true
    targets: []
    awsHealthEvents:
      enabled: false
      agencyName: aws.health
`

type dryRunPack struct {
	Category string                 `json:"category"`
	Time     int64                  `json:"time"`
	TimeUTC  string                 `json:"timeUTC"`
	Tags     map[string]string      `json:"tags"`
	Fields   map[string]json.Number `json:"fields"`
}

func TestDryRunPrintsMaskedPacksAndLeavesStateAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WHATAP_OPEN_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "scrape_config.yaml"), []byte(dryRunConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	scheduled := healthEvent("AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED", types.EventStatusCodeUpcoming, t0.Add(-2*time.Hour))
	// An ARN with an account number, to prove it is masked on stdout.
	scheduled.Arn = aws.String("arn:aws:health:ap-northeast-2:111122223333:event/EC2/AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED/EXAMPLE")
	api.put(scheduled, time.Time{})
	api.put(healthEvent("AWS_RDS_MAINTENANCE_SCHEDULED", types.EventStatusCodeOpen, t0.Add(-time.Hour)), time.Time{})
	api.put(healthEvent("OLDER_THAN_THE_LOOKBACK", types.EventStatusCodeOpen, t0.Add(-30*time.Hour)), time.Time{})
	factory := &fakeFactory{apis: map[string]EventsAPI{"us-east-2": api}}
	dns := &fakeDNS{answer: "health.us-east-2.amazonaws.com."}
	var stdout, stderr bytes.Buffer

	code := dryRun([]string{"-lookback", "24h"}, &stdout, &stderr, factory, dns.lookup, clock.Now)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr.String())
	}
	var packs []dryRunPack
	if err := json.Unmarshal(stdout.Bytes(), &packs); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if len(packs) != 2 {
		t.Fatalf("got %d packs:\n%s", len(packs), stdout.String())
	}
	first := packs[0]
	if first.Category != "aws_healthapi" || first.Time != t0.Add(-2*time.Hour).UnixMilli() || first.TimeUTC != "2026-11-25T01:00:00.000Z" {
		t.Fatalf("first pack %+v", first)
	}
	if first.Tags["agency"] != "aws.health" || first.Tags["statusCode"] != "upcoming" ||
		first.Tags["arn"] != "arn:aws:health:ap-northeast-2:<account>:event/EC2/AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED/EXAMPLE" {
		t.Fatalf("first pack tags %v", first.Tags)
	}
	if first.Fields["lastUpdatedTime"].String() != fmt.Sprint(t0.Add(-2*time.Hour).UnixMilli()) || first.Fields["start"].String() != fmt.Sprint(t0.Add(-3*time.Hour).UnixMilli()) {
		t.Fatalf("first pack fields %v, want long values as JSON numbers", first.Fields)
	}
	if _, ok := first.Fields["end"]; ok {
		t.Fatal("an event without endTime must not get an end field")
	}
	out := stdout.String()
	if strings.Contains(out, "111122223333") || strings.Contains(stderr.String(), "111122223333") {
		t.Fatalf("account number printed:\n%s\n%s", out, stderr.String())
	}
	// Tags and fields are printed in wire order.
	order := []string{`"arn"`, `"service"`, `"region"`, `"availabilityZone"`, `"eventScopeCode"`, `"eventTypeCategory"`, `"eventTypeCode"`, `"statusCode"`, `"agency"`, `"start"`, `"lastUpdatedTime"`}
	last := -1
	for _, key := range order {
		i := strings.Index(out, key)
		if i <= last {
			t.Fatalf("%s out of order in\n%s", key, out)
		}
		last = i
	}
	if from, to := api.lastWindow(); !from.Equal(t0.Add(-3*time.Minute-24*time.Hour)) || !to.Equal(t0.Add(-3*time.Minute)) {
		t.Fatalf("window %v..%v", from, to)
	}
	if !strings.Contains(stderr.String(), "nothing is sent to WhaTap") || !strings.Contains(stderr.String(), "endpoint us-east-2 (dns): window") {
		t.Fatalf("stderr:\n%s", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(home, DefaultStateFileName)); !os.IsNotExist(err) {
		t.Fatalf("dry run touched the state file (stat err %v)", err)
	}
}

func TestDryRunFlagsOverrideAndFailures(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WHATAP_OPEN_HOME", home) // no scrape_config.yaml there
	api := &fakeHealth{errs: []error{apiError("SubscriptionRequiredException")}}
	factory := &fakeFactory{apis: map[string]EventsAPI{"us-east-1": api}}
	dns := usEast1()
	var stdout, stderr bytes.Buffer
	code := dryRun([]string{"-region", "us-east-1", "-role-arn", "arn:aws:iam::111122223333:role/R", "-external-id", "example-id"},
		&stdout, &stderr, factory, dns.lookup, func() time.Time { return t0 })
	if code != 1 {
		t.Fatalf("exit %d, want 1 for a failed request\n%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("stdout %q", stdout.String())
	}
	errOut := stderr.String()
	if !strings.Contains(errOut, "FAILED [subscription-required] endpoint us-east-1") || !strings.Contains(errOut, "Business or higher AWS Support plan") {
		t.Fatalf("stderr:\n%s", errOut)
	}
	if strings.Contains(errOut, "111122223333") || strings.Contains(errOut, "example-id") {
		t.Fatalf("stderr leaks the account or external ID:\n%s", errOut)
	}
	if dns.calls() != 0 {
		t.Fatal("-region must skip the CNAME lookup")
	}
	if from, _ := api.lastWindow(); !from.Equal(t0.Add(-DefaultDelay - DefaultInitialLookback)) {
		t.Fatalf("default lookback window starts at %v", from)
	}
}

func TestDryRunUsageErrors(t *testing.T) {
	t.Setenv("WHATAP_OPEN_HOME", t.TempDir())
	cases := map[string][]string{
		"bad flag":        {"-nope"},
		"extra argument":  {"extra"},
		"missing config":  {"-config", filepath.Join(t.TempDir(), "absent.yaml")},
		"negative window": {"-lookback", "-1h"},
		"window too long": {"-lookback", "2160h"},
		"bad region":      {"-region", "seoul"},
		"bad role":        {"-role-arn", "arn:aws:iam::111122223333:user/u"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			factory := &fakeFactory{}
			dns := usEast1()
			var stdout, stderr bytes.Buffer
			if code := dryRun(args, &stdout, &stderr, factory, dns.lookup, func() time.Time { return t0 }); code != 2 {
				t.Fatalf("exit %d, want 2\n%s", code, stderr.String())
			}
			if factory.calls() != 0 || dns.calls() != 0 || stdout.Len() != 0 {
				t.Fatalf("usage error reached AWS (%d clients, %d lookups) or stdout %q", factory.calls(), dns.calls(), stdout.String())
			}
		})
	}
}
