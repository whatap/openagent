package healthevent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/health"
	"github.com/aws/aws-sdk-go-v2/service/health/types"
	"github.com/aws/smithy-go"
)

func apiError(code string) error {
	return &smithy.GenericAPIError{Code: code, Message: "User: arn:aws:sts::111122223333:assumed-role/R/s is not authorized"}
}

func TestFetchWindowFollowsNextTokenWithOnlyTheTimeFilter(t *testing.T) {
	api := &fakeHealth{}
	for i := 0; i < 250; i++ {
		api.put(healthEvent(fmt.Sprintf("CODE_%03d", i), types.EventStatusCodeOpen, t0.Add(-time.Duration(250-i)*time.Second)), time.Time{})
	}
	start, end := t0.Add(-time.Hour), t0
	events, pages, err := fetchWindow(context.Background(), api, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 250 || pages != 3 {
		t.Fatalf("got %d events in %d pages, want 250 in 3", len(events), pages)
	}
	if aws.ToString(events[0].EventTypeCode) != "CODE_249" || aws.ToString(events[249].EventTypeCode) != "CODE_000" {
		t.Fatal("events lost or reordered across pages")
	}
	// Like the agency: lastUpdatedTimes {from, to} and nothing else (no
	// service, region or status filter).
	wantFilter := types.EventFilter{LastUpdatedTimes: []types.DateTimeRange{{From: aws.Time(start), To: aws.Time(end)}}}
	wantTokens := []string{"", "100", "200"}
	for i, call := range api.calls {
		if got := aws.ToString(call.NextToken); got != wantTokens[i] {
			t.Fatalf("call %d token = %q, want %q", i, got, wantTokens[i])
		}
		if call.Filter == nil || !reflect.DeepEqual(*call.Filter, wantFilter) {
			t.Fatalf("call %d filter = %+v, want only lastUpdatedTimes %v..%v", i, call.Filter, start, end)
		}
		if aws.ToInt32(call.MaxResults) != 100 || call.Locale != nil {
			t.Fatalf("call %d maxResults %d locale %v", i, aws.ToInt32(call.MaxResults), call.Locale)
		}
	}
}

type loopingToken struct{ calls int }

func (l *loopingToken) DescribeEvents(context.Context, *health.DescribeEventsInput, ...func(*health.Options)) (*health.DescribeEventsOutput, error) {
	l.calls++
	return &health.DescribeEventsOutput{NextToken: aws.String("same")}, nil
}

func TestFetchWindowStopsOnRepeatedToken(t *testing.T) {
	if _, _, err := fetchWindow(context.Background(), &loopingToken{}, t0.Add(-time.Hour), t0); err == nil || !strings.Contains(err.Error(), "repeated a nextToken") {
		t.Fatalf("err = %v", err)
	}
}

// endlessPages returns a new token on every page, as a broken API would.
type endlessPages struct{ calls int }

func (e *endlessPages) DescribeEvents(context.Context, *health.DescribeEventsInput, ...func(*health.Options)) (*health.DescribeEventsOutput, error) {
	e.calls++
	return &health.DescribeEventsOutput{
		Events:    []types.Event{healthEvent(fmt.Sprintf("E%d", e.calls), types.EventStatusCodeOpen, t0)},
		NextToken: aws.String(fmt.Sprintf("token-%d", e.calls)),
	}, nil
}

func TestFetchWindowStopsAtThePageLimit(t *testing.T) {
	api := &endlessPages{}
	events, pages, err := fetchWindow(context.Background(), api, t0.Add(-time.Hour), t0)
	if err == nil || !strings.Contains(err.Error(), "more than 100 pages") || events != nil {
		t.Fatalf("err = %v, %d events", err, len(events))
	}
	if api.calls != maxPagesPerRound || pages != maxPagesPerRound {
		t.Fatalf("%d calls, %d pages; want the loop to stop at %d", api.calls, pages, maxPagesPerRound)
	}
}

func TestFirstRoundLooksBackInitialLookbackBehindTheDelay(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	api.put(healthEvent("OLD", types.EventStatusCodeOpen, t0.Add(-20*time.Minute)), time.Time{})
	api.put(healthEvent("RECENT", types.EventStatusCodeOpen, t0.Add(-5*time.Minute)), time.Time{})
	api.put(healthEvent("INSIDE_DELAY", types.EventStatusCodeOpen, t0.Add(-time.Minute)), time.Time{})
	sink := &recordingSink{}
	factory := &fakeFactory{apis: map[string]EventsAPI{"us-east-1": api}}
	c := newTestCollector(factory, sink.send, clock, &logCapture{}, usEast1())

	res := c.RunCycle(context.Background(), testConfig(t))
	if res.Queued != 1 || !reflect.DeepEqual(sink.sent(), []string{"RECENT/open"}) {
		t.Fatalf("queued %d %v; want only the update inside [now-delay-initialLookback, now-delay]", res.Queued, sink.sent())
	}
	if from, to := api.lastWindow(); !from.Equal(t0.Add(-13*time.Minute)) || !to.Equal(t0.Add(-3*time.Minute)) {
		t.Fatalf("window = %v..%v", from, to)
	}
	if !reflect.DeepEqual(factory.regions, []string{"us-east-1"}) || res.RegionSource != regionFromDNS {
		t.Fatalf("regions %v source %s", factory.regions, res.RegionSource)
	}
}

func TestOverlapSkipsSentVersionsAndCatchesLateOnes(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	api.put(healthEvent("A", types.EventStatusCodeOpen, t0.Add(-6*time.Minute)), time.Time{})
	api.put(healthEvent("B", types.EventStatusCodeOpen, t0.Add(-4*time.Minute)), time.Time{})
	// Updated before the first window's end but listed only afterwards.
	api.put(healthEvent("LATE", types.EventStatusCodeOpen, t0.Add(-210*time.Second)), t0.Add(30*time.Second))
	api.put(healthEvent("NEXT", types.EventStatusCodeOpen, t0.Add(-150*time.Second)), time.Time{})
	sink := &recordingSink{}
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, sink.send, clock, &logCapture{}, usEast1())
	cfg := testConfig(t)

	c.RunCycle(context.Background(), cfg)
	if got := sink.sent(); !reflect.DeepEqual(got, []string{"A/open", "B/open"}) {
		t.Fatalf("round 1 sent %v", got)
	}
	sink.reset()
	clock.Set(t0.Add(time.Minute))
	res := c.RunCycle(context.Background(), cfg)
	if got := sink.sent(); !reflect.DeepEqual(got, []string{"LATE/open", "NEXT/open"}) {
		t.Fatalf("round 2 sent %v, want the late update and NEXT once, in time order", got)
	}
	if res.Duplicates != 2 {
		t.Fatalf("duplicates = %d, want A and B", res.Duplicates)
	}
	if from, to := api.lastWindow(); !from.Equal(t0.Add(-8*time.Minute)) || !to.Equal(t0.Add(-2*time.Minute)) {
		t.Fatalf("round 2 window = %v..%v, want previous end minus overlap .. now-delay", from, to)
	}
}

func TestUpdatedEventIsSentAgainLikeTheAgency(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	first := healthEvent("MAINTENANCE", types.EventStatusCodeOpen, t0.Add(-5*time.Minute))
	api.put(first, time.Time{})
	sink := &recordingSink{}
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, sink.send, clock, &logCapture{}, usEast1())
	cfg := testConfig(t)
	c.RunCycle(context.Background(), cfg)

	// AWS posts an update to the open event: only lastUpdatedTime changes.
	updatedAt := t0.Add(-150 * time.Second)
	updated := first
	updated.LastUpdatedTime = aws.Time(updatedAt)
	api.put(updated, time.Time{})
	clock.Set(t0.Add(time.Minute))
	c.RunCycle(context.Background(), cfg)

	// Then AWS closes it: new lastUpdatedTime, status and end.
	closedAt := t0.Add(-30 * time.Second)
	closed := first
	closed.StatusCode = types.EventStatusCodeClosed
	closed.LastUpdatedTime = aws.Time(closedAt)
	closed.EndTime = aws.Time(closedAt)
	api.put(closed, time.Time{})
	clock.Set(t0.Add(3 * time.Minute))
	c.RunCycle(context.Background(), cfg)
	// The next window still covers the last update (overlap): not sent twice.
	clock.Set(t0.Add(4 * time.Minute))
	if res := c.RunCycle(context.Background(), cfg); res.Duplicates != 1 || res.Queued != 0 {
		t.Fatalf("round 4 = %+v, want the closed version skipped as already sent", res)
	}

	if got := sink.sent(); !reflect.DeepEqual(got, []string{"MAINTENANCE/open", "MAINTENANCE/open", "MAINTENANCE/closed"}) {
		t.Fatalf("sent %v, want the event and each of its updates once", got)
	}
	if p := sink.packs[1]; p.Time != updatedAt.UnixMilli() || p.Data.GetLong(fieldLastUpdatedTime) != updatedAt.UnixMilli() {
		t.Fatalf("update pack time %d fields %v", p.Time, p.Data)
	}
	if p := sink.packs[2]; p.Time != closedAt.UnixMilli() || p.Data.GetLong(fieldEnd) != closedAt.UnixMilli() {
		t.Fatalf("closing pack time %d fields %v", p.Time, p.Data)
	}
}

func TestSendsInTimeOrderAcrossPages(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock, pageSize: 2}
	api.put(healthEvent("X", types.EventStatusCodeOpen, t0.Add(-6*time.Minute)), time.Time{})
	api.put(healthEvent("Y", types.EventStatusCodeOpen, t0.Add(-5*time.Minute)), time.Time{})
	api.put(healthEvent("Z", types.EventStatusCodeOpen, t0.Add(-5*time.Minute)), time.Time{})
	sink := &recordingSink{}
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, sink.send, clock, &logCapture{}, usEast1())
	res := c.RunCycle(context.Background(), testConfig(t))
	// The API lists the newest update first (Y, Z | X); the agency sorted by
	// time with a stable sort before sending.
	if res.Pages != 2 || !reflect.DeepEqual(sink.sent(), []string{"X/open", "Y/open", "Z/open"}) {
		t.Fatalf("%d pages, sent %v", res.Pages, sink.sent())
	}
}

func TestStateFileResumesAfterRestart(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	api.put(healthEvent("A", types.EventStatusCodeOpen, t0.Add(-6*time.Minute)), time.Time{})
	api.put(healthEvent("B", types.EventStatusCodeOpen, t0.Add(-4*time.Minute)), time.Time{})
	factory := &fakeFactory{apis: map[string]EventsAPI{"*": api}}
	cfg := testConfig(t)

	first := &recordingSink{}
	newTestCollector(factory, first.send, clock, &logCapture{}, usEast1()).RunCycle(context.Background(), cfg)
	if len(first.packs) != 2 {
		t.Fatalf("first process sent %d", len(first.packs))
	}
	raw, err := os.ReadFile(cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	var state persistedState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	saved, ok := state.Cursors["default"]
	if !ok || saved.LastEndMs != t0.Add(-3*time.Minute).UnixMilli() || len(saved.Seen) != 2 {
		t.Fatalf("state = %s", raw)
	}

	// The agent restarts ten minutes later: no gap, no duplicates.
	api.put(healthEvent("WHILE_STOPPED", types.EventStatusCodeOpen, t0.Add(4*time.Minute)), time.Time{})
	clock.Set(t0.Add(10 * time.Minute))
	second := &recordingSink{}
	res := newTestCollector(factory, second.send, clock, &logCapture{}, usEast1()).RunCycle(context.Background(), cfg)
	if from, _ := api.lastWindow(); !from.Equal(t0.Add(-8 * time.Minute)) {
		t.Fatalf("restart window starts at %v, want saved end minus overlap", from)
	}
	if got := second.sent(); !reflect.DeepEqual(got, []string{"WHILE_STOPPED/open"}) {
		t.Fatalf("after restart sent %v", got)
	}
	if res.Duplicates != 2 {
		t.Fatalf("restored de-duplication missed: %d duplicates", res.Duplicates)
	}
}

func TestCatchUpIsCappedByMaxCatchUp(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	cfg := testConfig(t)
	old := map[string]*cursor{"default": {lastEnd: t0.Add(-72 * time.Hour), seen: newSeenSet(0)}}
	if err := saveState(cfg.StateFile, old); err != nil {
		t.Fatal(err)
	}
	logs := &logCapture{}
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, (&recordingSink{}).send, clock, logs, usEast1())
	c.RunCycle(context.Background(), cfg)
	if from, to := api.lastWindow(); !from.Equal(to.Add(-24*time.Hour)) || !to.Equal(t0.Add(-3*time.Minute)) {
		t.Fatalf("window %v..%v, want the last maxCatchUp before now-delay", from, to)
	}
	if logs.count("older than maxCatchUp") != 1 {
		t.Fatalf("skipped range not logged:\n%s", logs.all())
	}
}

func TestReadErrorKeepsWindowUntilRecovery(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	sink := &recordingSink{}
	logs := &logCapture{}
	cfg := testConfig(t)
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, sink.send, clock, logs, usEast1())
	c.RunCycle(context.Background(), cfg) // cursor at t0-3m

	api.errs = []error{fmt.Errorf("operation error Health: DescribeEvents: %w", apiError("AccessDeniedException")), apiError("AccessDeniedException")}
	api.put(healthEvent("DURING_OUTAGE", types.EventStatusCodeOpen, t0.Add(-2*time.Minute)), time.Time{})
	clock.Set(t0.Add(2 * time.Minute))
	if res := c.RunCycle(context.Background(), cfg); res.Class != classAccessDenied || res.Advanced || res.Queued != 0 {
		t.Fatalf("round 2 = %+v", res)
	}
	clock.Set(t0.Add(3 * time.Minute))
	c.RunCycle(context.Background(), cfg)

	clock.Set(t0.Add(4 * time.Minute))
	res := c.RunCycle(context.Background(), cfg)
	if from, _ := api.lastWindow(); !from.Equal(t0.Add(-8*time.Minute)) || !res.Advanced {
		t.Fatalf("resumed from %v (advanced %v), want the last good end (t0-3m) minus overlap", from, res.Advanced)
	}
	if got := sink.sent(); !reflect.DeepEqual(got, []string{"DURING_OUTAGE/open"}) {
		t.Fatalf("after recovery sent %v", got)
	}
	if logs.count("111122223333") != 0 {
		t.Fatalf("account number reached the log:\n%s", logs.all())
	}
	if logs.count("[access-denied]") != 1 || logs.count("works again") != 1 {
		t.Fatalf("want one rate-limited error line and one recovery line:\n%s", logs.all())
	}
}

// SubscriptionRequiredException (no Business or higher support plan) is an
// account state: the window moves on as the agency did, AWS is asked again
// every 15 minutes and the line is logged at most once an hour.
func TestSubscriptionRequiredMovesOnAndLogsOncePerHour(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	sub := fmt.Errorf("operation error Health: DescribeEvents: %w", apiError("SubscriptionRequiredException"))
	api.errs = []error{sub, sub, sub, sub, sub}
	sink := &recordingSink{}
	logs := &logCapture{}
	cfg := testConfig(t)
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, sink.send, clock, logs, usEast1())

	res := c.RunCycle(context.Background(), cfg)
	if res.Class != classSubscription || !res.Advanced {
		t.Fatalf("round 1 = %+v, want subscription-required with the window moved on", res)
	}
	loaded, err := loadState(cfg.StateFile)
	if err != nil || !loaded["default"].lastEnd.Equal(t0.Add(-3*time.Minute)) {
		t.Fatalf("saved cursor %+v err %v", loaded["default"], err)
	}
	const planLine = "needs a Business or higher AWS Support plan"
	if logs.count(planLine) != 1 || logs.count("[subscription-required]") != 1 {
		t.Fatalf("want one clear support plan line:\n%s", logs.all())
	}
	clock.Set(t0.Add(time.Minute))
	if res := c.RunCycle(context.Background(), cfg); !res.Skipped || api.callCount() != 1 {
		t.Fatalf("round at +1m = %+v after %d calls; want no request before the 15m retry", res, api.callCount())
	}
	for _, at := range []time.Duration{15, 30, 45} {
		clock.Set(t0.Add(at * time.Minute))
		if res := c.RunCycle(context.Background(), cfg); res.Class != classSubscription {
			t.Fatalf("round at +%dm = %+v", at, res)
		}
	}
	if api.callCount() != 4 || logs.count(planLine) != 1 {
		t.Fatalf("%d calls, %d plan lines; want 4 calls and the line once within the hour:\n%s", api.callCount(), logs.count(planLine), logs.all())
	}
	clock.Set(t0.Add(60 * time.Minute))
	c.RunCycle(context.Background(), cfg)
	if logs.count(planLine) != 2 || logs.count("(3 similar messages suppressed)") != 1 {
		t.Fatalf("hourly reminder missing:\n%s", logs.all())
	}

	// The plan is enabled. Updates from the time without a plan are not sent
	// as new records; the next one is.
	api.put(healthEvent("WITHOUT_PLAN", types.EventStatusCodeOpen, t0.Add(20*time.Minute)), time.Time{})
	api.put(healthEvent("WITH_PLAN", types.EventStatusCodeOpen, t0.Add(70*time.Minute)), time.Time{})
	clock.Set(t0.Add(75 * time.Minute))
	res = c.RunCycle(context.Background(), cfg)
	if from, _ := api.lastWindow(); !from.Equal(t0.Add(52*time.Minute)) || !res.Advanced {
		t.Fatalf("window after the plan starts at %v (advanced %v), want the last skipped end (+57m) minus overlap", from, res.Advanced)
	}
	if got := sink.sent(); !reflect.DeepEqual(got, []string{"WITH_PLAN/open"}) {
		t.Fatalf("sent %v", got)
	}
	if logs.count("works again") != 1 || logs.count("111122223333") != 0 {
		t.Fatalf("log:\n%s", logs.all())
	}
}

func TestExpiredCredentialsAreInvalidated(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock, errs: []error{apiError("ExpiredTokenException")}}
	factory := &fakeFactory{apis: map[string]EventsAPI{"*": api}}
	cfg := testConfig(t)
	c := newTestCollector(factory, (&recordingSink{}).send, clock, &logCapture{}, usEast1())
	res := c.RunCycle(context.Background(), cfg)
	if res.Class != classCredentials || res.Advanced || factory.invalidated != 1 {
		t.Fatalf("result %+v, invalidated %d", res, factory.invalidated)
	}
	// The next round asks again right away (no backoff for credentials).
	clock.Set(t0.Add(time.Minute))
	if res := c.RunCycle(context.Background(), cfg); !res.Advanced {
		t.Fatalf("second round %+v", res)
	}
}

func TestThrottledCollectorBacksOff(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock, errs: []error{apiError("ThrottlingException"), apiError("Throttling")}}
	cfg := testConfig(t)
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, (&recordingSink{}).send, clock, &logCapture{}, usEast1())

	if res := c.RunCycle(context.Background(), cfg); res.Class != classThrottled {
		t.Fatalf("round 1 = %+v", res)
	}
	clock.Set(t0.Add(time.Minute)) // inside the 2x interval backoff
	if res := c.RunCycle(context.Background(), cfg); !res.Skipped || api.callCount() != 1 {
		t.Fatalf("round 2 = %+v after %d calls; want skipped", res, api.callCount())
	}
	clock.Set(t0.Add(2 * time.Minute))
	if res := c.RunCycle(context.Background(), cfg); res.Class != classThrottled {
		t.Fatalf("round 3 = %+v", res)
	}
	if next := c.cursors["default"].nextTry; !next.Equal(t0.Add(6 * time.Minute)) {
		t.Fatalf("second backoff ends at %v, want +4m", next)
	}
	clock.Set(t0.Add(6 * time.Minute))
	if res := c.RunCycle(context.Background(), cfg); !res.Advanced {
		t.Fatalf("round after backoff = %+v", res)
	}
	if got := throttleBackoff(time.Minute, 10); got != maxThrottleBackoff {
		t.Fatalf("backoff cap = %v", got)
	}
}

func TestSendFailureKeepsWindowAndSkipsQueuedEvents(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock}
	api.put(healthEvent("A", types.EventStatusCodeOpen, t0.Add(-6*time.Minute)), time.Time{})
	api.put(healthEvent("B", types.EventStatusCodeOpen, t0.Add(-5*time.Minute)), time.Time{})
	api.put(healthEvent("C", types.EventStatusCodeOpen, t0.Add(-4*time.Minute)), time.Time{})
	sink := &recordingSink{failAt: 2, err: errQueueFull}
	cfg := testConfig(t)
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, sink.send, clock, &logCapture{}, usEast1())

	res := c.RunCycle(context.Background(), cfg)
	if res.SendErr == nil || res.Advanced || res.Queued != 1 {
		t.Fatalf("round 1 = %+v", res)
	}
	clock.Set(t0.Add(time.Minute))
	res = c.RunCycle(context.Background(), cfg)
	if got := sink.sent(); !reflect.DeepEqual(got, []string{"A/open", "B/open", "C/open"}) {
		t.Fatalf("sent %v, want each event exactly once", got)
	}
	if from, _ := api.lastWindow(); !from.Equal(t0.Add(-12*time.Minute)) || !res.Advanced {
		t.Fatalf("retry window starts at %v (advanced %v), want initialLookback from the new now: the cursor did not move", from, res.Advanced)
	}
}

func TestPanicDuringRoundIsRecovered(t *testing.T) {
	clock := &fakeClock{now: t0}
	api := &fakeHealth{clock: clock, panic: "boom"}
	logs := &logCapture{}
	cfg := testConfig(t)
	c := newTestCollector(&fakeFactory{apis: map[string]EventsAPI{"*": api}}, (&recordingSink{}).send, clock, logs, usEast1())
	res := c.RunCycle(context.Background(), cfg)
	if res.Panic == nil || logs.count("recovered from a panic") != 1 {
		t.Fatalf("panic not recovered: %+v\n%s", res, logs.all())
	}
	if _, err := os.Stat(cfg.StateFile); !os.IsNotExist(err) {
		t.Fatalf("a panicking round must not advance the state (stat err %v)", err)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		err  error
		want errorClass
	}{
		{apiError("SubscriptionRequiredException"), classSubscription},
		{fmt.Errorf("operation error Health: DescribeEvents, https response error StatusCode: 400: %w", apiError("SubscriptionRequiredException")), classSubscription},
		{apiError("AccessDeniedException"), classAccessDenied},
		{fmt.Errorf("failed to refresh cached credentials, operation error STS: AssumeRole: %w", apiError("AccessDenied")), classAccessDenied},
		{apiError("ExpiredTokenException"), classCredentials},
		{apiError("UnrecognizedClientException"), classCredentials},
		{errors.New("failed to refresh cached credentials, no EC2 IMDS role found"), classCredentials},
		{apiError("ThrottlingException"), classThrottled},
		{fmt.Errorf("exceeded maximum number of attempts, 5: %w", apiError("TooManyRequestsException")), classThrottled},
		{context.DeadlineExceeded, classTimeout},
		{apiError("InvalidPaginationToken"), classOther},
		{errors.New("dial tcp: no route to host"), classOther},
	}
	for _, tc := range cases {
		if got := classify(tc.err); got != tc.want {
			t.Errorf("classify(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestWindow(t *testing.T) {
	cfg := DefaultConfig("")
	noDelay := cfg
	noDelay.Delay = 0
	cases := []struct {
		name      string
		cfg       Config
		lastEnd   time.Time
		wantStart time.Time
		wantEnd   time.Time
		wantGap   bool
	}{
		{"first round", cfg, time.Time{}, t0.Add(-13 * time.Minute), t0.Add(-3 * time.Minute), false},
		{"normal", cfg, t0.Add(-4 * time.Minute), t0.Add(-9 * time.Minute), t0.Add(-3 * time.Minute), false},
		{"long stop", cfg, t0.Add(-48 * time.Hour), t0.Add(-3*time.Minute - 24*time.Hour), t0.Add(-3 * time.Minute), true},
		{"clock went back", cfg, t0.Add(time.Hour), t0.Add(-8 * time.Minute), t0.Add(-3 * time.Minute), false},
		{"no delay", noDelay, t0.Add(-time.Minute), t0.Add(-6 * time.Minute), t0, false},
	}
	for _, tc := range cases {
		start, end, gap := window(tc.lastEnd, t0, tc.cfg)
		if !start.Equal(tc.wantStart) || !end.Equal(tc.wantEnd) || gap.IsZero() == tc.wantGap {
			t.Errorf("%s: %v..%v gap %v", tc.name, start, end, gap)
		}
	}
}

func TestLogLimiter(t *testing.T) {
	l := newLogLimiter(10 * time.Minute)
	if ok, _ := l.allow("k", t0); !ok {
		t.Fatal("first line suppressed")
	}
	for i := 1; i <= 3; i++ {
		if ok, _ := l.allow("k", t0.Add(time.Duration(i)*time.Minute)); ok {
			t.Fatal("repeat within the period let through")
		}
	}
	if ok, n := l.allow("k", t0.Add(11*time.Minute)); !ok || n != 3 {
		t.Fatalf("after the period ok=%v suppressed=%d", ok, n)
	}
}
