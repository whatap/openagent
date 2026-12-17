package healthevent

import (
	"testing"
	"time"
)

func newTestRunner(section func() map[string]interface{}, factory *fakeFactory, dns *fakeDNS, ready bool, clock *fakeClock, logs *logCapture) *runner {
	c := newTestCollector(factory, (&recordingSink{}).send, clock, logs, dns)
	r := newRunner(section, "", c, func() bool { return ready })
	r.now = clock.Now
	r.sleep = func(time.Duration) {}
	r.infof, r.errorf = logs.fn("INFO"), logs.fn("ERROR")
	return r
}

// Omitted, enabled left out and explicitly false: no AWS client, no DNS
// lookup, whatever else the section holds.
func TestRunnerStaysIdleWhenDisabled(t *testing.T) {
	for name, section := range map[string]map[string]interface{}{
		"section omitted": nil,
		"enabled omitted": {"region": "us-east-1"},
		"enabled false":   {"enabled": false, "region": "us-east-1"},
	} {
		t.Run(name, func(t *testing.T) {
			factory := &fakeFactory{}
			dns := usEast1()
			r := newTestRunner(func() map[string]interface{} { return section }, factory, dns, true, &fakeClock{now: t0}, &logCapture{})
			for i := 0; i < 3; i++ {
				if wait := r.step(); wait != idlePoll {
					t.Fatalf("wait %v", wait)
				}
			}
			if factory.calls() != 0 || dns.calls() != 0 {
				t.Fatalf("a disabled collector created %d AWS clients and made %d DNS lookups", factory.calls(), dns.calls())
			}
		})
	}
}

func TestRunnerFollowsTheSectionEveryRound(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	factory := &fakeFactory{apis: map[string]EventsAPI{"*": api}}
	dns := usEast1()
	logs := &logCapture{}
	state := t.TempDir() + "/state.json"
	section := map[string]interface{}{"enabled": true, "stateFile": state}
	ready := false
	r := newTestRunner(func() map[string]interface{} { return section }, factory, dns, false, clock, logs)
	r.ready = func() bool { return ready }

	if wait := r.step(); wait != sessionPoll || api.callCount() != 0 || dns.calls() != 0 {
		t.Fatalf("before the session: wait %v, %d calls, %d lookups", wait, api.callCount(), dns.calls())
	}
	ready = true
	if wait := r.step(); wait != DefaultInterval || api.callCount() != 1 || dns.calls() != 1 {
		t.Fatalf("first round: wait %v, %d calls, %d lookups", wait, api.callCount(), dns.calls())
	}
	if logs.count("AWS Health event collection enabled") != 1 || logs.count("waiting for the collector session") != 1 {
		t.Fatalf("log:\n%s", logs.all())
	}
	// The first round is logged even without events; later empty rounds are not.
	r.step()
	if n := logs.count("queued 0 event pack(s) [endpoint us-east-1 (dns)"); n != 1 {
		t.Fatalf("round summary logged %d times:\n%s", n, logs.all())
	}

	section = map[string]interface{}{"enabled": false}
	r.step()
	r.step()
	if logs.count("AWS Health event collection disabled") != 1 || api.callCount() != 2 {
		t.Fatalf("after disabling: %d calls\n%s", api.callCount(), logs.all())
	}
	section = map[string]interface{}{"enabled": true, "region": "us-east-2", "stateFile": state}
	r.step()
	if api.callCount() != 3 || dns.calls() != 2 || factory.regions[len(factory.regions)-1] != "us-east-2" {
		t.Fatalf("re-enabled with a region: %d calls, %d lookups, regions %v", api.callCount(), dns.calls(), factory.regions)
	}
}

func TestRunnerReportsInvalidConfigOnce(t *testing.T) {
	logs := &logCapture{}
	factory := &fakeFactory{}
	dns := usEast1()
	section := map[string]interface{}{"enabled": true, "region": "seoul"}
	r := newTestRunner(func() map[string]interface{} { return section }, factory, dns, true, &fakeClock{now: t0}, logs)
	for i := 0; i < 3; i++ {
		if wait := r.step(); wait != idlePoll {
			t.Fatalf("wait %v", wait)
		}
	}
	if logs.count("is invalid") != 1 || factory.calls() != 0 || dns.calls() != 0 {
		t.Fatalf("want one config error and no AWS client:\n%s", logs.all())
	}
}

func TestRunnerSurvivesPanics(t *testing.T) {
	logs := &logCapture{}
	r := newTestRunner(func() map[string]interface{} { panic("config exploded") }, &fakeFactory{}, usEast1(), true, &fakeClock{now: t0}, logs)
	if wait := r.safeStep(); wait != panicRetryDelay {
		t.Fatalf("wait %v", wait)
	}
	if logs.count("recovered from a panic") != 1 {
		t.Fatalf("log:\n%s", logs.all())
	}
}
