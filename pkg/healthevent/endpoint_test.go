package healthevent

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/health/types"
)

func TestRegionFromCNAME(t *testing.T) {
	cases := []struct {
		name   string
		want   string
		wantOK bool
	}{
		{"health.us-east-1.amazonaws.com.", "us-east-1", true},
		{"health.us-east-2.amazonaws.com", "us-east-2", true},
		{" HEALTH.US-EAST-2.AMAZONAWS.COM. ", "us-east-2", true},
		{"health.cn-northwest-1.amazonaws.com.cn.", "cn-northwest-1", true},
		{"global.health.amazonaws.com.", "", false}, // no CNAME: the name itself
		{"health.amazonaws.com.", "", false},
		{"us-east-1.amazonaws", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := regionFromCNAME(tc.name)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("regionFromCNAME(%q) = %q, %v; want %q, %v", tc.name, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestEndpointRegionSources(t *testing.T) {
	cases := []struct {
		name       string
		config     string
		answer     string
		dnsErr     error
		wantRegion string
		wantSource string
		wantLookup int
		wantWarn   int
	}{
		{"configured region wins, no lookup", "eu-west-1", "health.us-east-2.amazonaws.com.", nil, "eu-west-1", regionFromConfig, 0, 0},
		{"active region from the CNAME", "", "health.us-east-2.amazonaws.com.", nil, "us-east-2", regionFromDNS, 1, 0},
		{"lookup failure falls back", "", "", errors.New("lookup global.health.amazonaws.com: no such host"), "us-east-1", regionFromFallback, 1, 1},
		{"no CNAME falls back", "", "global.health.amazonaws.com.", nil, "us-east-1", regionFromFallback, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{now: t0}
			dns := &fakeDNS{answer: tc.answer, err: tc.dnsErr}
			factory := &fakeFactory{apis: map[string]EventsAPI{"*": &fakeHealth{clock: clock}}}
			logs := &logCapture{}
			c := newTestCollector(factory, (&recordingSink{}).send, clock, logs, dns)
			cfg := testConfig(t)
			cfg.Region = tc.config
			res := c.RunCycle(context.Background(), cfg)
			if res.Region != tc.wantRegion || res.RegionSource != tc.wantSource || !res.Advanced {
				t.Fatalf("round = %+v", res)
			}
			if !reflect.DeepEqual(factory.regions, []string{tc.wantRegion}) || dns.calls() != tc.wantLookup {
				t.Fatalf("client regions %v, %d lookups", factory.regions, dns.calls())
			}
			if dns.calls() > 0 && dns.hosts[0] != GlobalEndpoint {
				t.Fatalf("looked up %q", dns.hosts[0])
			}
			if logs.count("could not read the active AWS Health region") != tc.wantWarn {
				t.Fatalf("log:\n%s", logs.all())
			}
		})
	}
}

// The active region is looked up every round; when it moves the collector asks
// the factory for a client of the new region and keeps its cursor.
func TestActiveRegionChangeSwitchesClientAndKeepsCursor(t *testing.T) {
	clock := &fakeClock{now: t0}
	east1, east2 := &fakeHealth{clock: clock}, &fakeHealth{clock: clock}
	east2.put(healthEvent("AFTER_FAILOVER", types.EventStatusCodeOpen, t0.Add(-2*time.Minute)), time.Time{})
	dns := usEast1()
	factory := &fakeFactory{apis: map[string]EventsAPI{"us-east-1": east1, "us-east-2": east2}}
	sink := &recordingSink{}
	logs := &logCapture{}
	cfg := testConfig(t)
	c := newTestCollector(factory, sink.send, clock, logs, dns)

	c.RunCycle(context.Background(), cfg)
	dns.set("health.us-east-2.amazonaws.com.", nil)
	clock.Set(t0.Add(time.Minute))
	res := c.RunCycle(context.Background(), cfg)
	if res.Region != "us-east-2" || !res.Advanced || east1.callCount() != 1 || east2.callCount() != 1 {
		t.Fatalf("round 2 = %+v, calls east-1 %d east-2 %d", res, east1.callCount(), east2.callCount())
	}
	if from, _ := east2.lastWindow(); !from.Equal(t0.Add(-8 * time.Minute)) {
		t.Fatalf("window after the switch starts at %v, want the cursor (t0-3m) minus overlap", from)
	}
	if !reflect.DeepEqual(sink.sent(), []string{"AFTER_FAILOVER/open"}) {
		t.Fatalf("sent %v", sink.sent())
	}
	if logs.count("region changed from us-east-1 to us-east-2 (dns)") != 1 || dns.calls() != 2 {
		t.Fatalf("%d lookups, log:\n%s", dns.calls(), logs.all())
	}
}
