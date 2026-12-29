package healthevent

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/health"
	"github.com/aws/aws-sdk-go-v2/service/health/types"
	"github.com/whatap/golib/lang/pack"
)

// t0 is the reference "now" of the collector tests.
var t0 = time.Date(2026, 11, 25, 3, 0, 0, 0, time.UTC)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// fakeEvent is the current version of an AWS Health event. DescribeEvents
// lists it only from visibleAt on, to model updates that show up a little
// after their lastUpdatedTime.
type fakeEvent struct {
	ev        types.Event
	visibleAt time.Time
}

// fakeHealth keeps one version per event ARN (an update replaces it), filters
// by lastUpdatedTimes [from, to] inclusive, lists the newest update first and
// pages with numeric tokens, like DescribeEvents.
type fakeHealth struct {
	mu       sync.Mutex
	clock    *fakeClock
	events   []fakeEvent
	pageSize int
	// errs are returned, one per call, before serving events (nil entries
	// serve normally).
	errs  []error
	calls []health.DescribeEventsInput
	panic interface{}
}

// put adds an event or replaces the version with the same ARN.
func (f *fakeHealth) put(ev types.Event, visibleAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.events {
		if aws.ToString(f.events[i].ev.Arn) == aws.ToString(ev.Arn) {
			f.events[i] = fakeEvent{ev: ev, visibleAt: visibleAt}
			return
		}
	}
	f.events = append(f.events, fakeEvent{ev: ev, visibleAt: visibleAt})
}

func (f *fakeHealth) DescribeEvents(_ context.Context, in *health.DescribeEventsInput, _ ...func(*health.Options)) (*health.DescribeEventsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, *in)
	if f.panic != nil {
		panic(f.panic)
	}
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		if err != nil {
			return nil, err
		}
	}
	if in.Filter == nil || len(in.Filter.LastUpdatedTimes) != 1 {
		return nil, errors.New("fake: want exactly one lastUpdatedTimes range")
	}
	from, to := *in.Filter.LastUpdatedTimes[0].From, *in.Filter.LastUpdatedTimes[0].To
	now := t0
	if f.clock != nil {
		now = f.clock.Now()
	}
	var matched []types.Event
	for _, fe := range f.events {
		if fe.visibleAt.After(now) || fe.ev.LastUpdatedTime == nil {
			continue
		}
		if fe.ev.LastUpdatedTime.Before(from) || fe.ev.LastUpdatedTime.After(to) {
			continue
		}
		matched = append(matched, fe.ev)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].LastUpdatedTime.After(*matched[j].LastUpdatedTime) })
	offset := 0
	if in.NextToken != nil {
		var err error
		if offset, err = strconv.Atoi(*in.NextToken); err != nil {
			return nil, fmt.Errorf("bad token %q", *in.NextToken)
		}
	}
	size := int(aws.ToInt32(in.MaxResults))
	if f.pageSize > 0 {
		size = f.pageSize
	}
	end := offset + size
	if end > len(matched) {
		end = len(matched)
	}
	out := &health.DescribeEventsOutput{Events: append([]types.Event(nil), matched[offset:end]...)}
	if end < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

func (f *fakeHealth) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// lastWindow returns the lastUpdatedTimes range of the latest call.
func (f *fakeHealth) lastWindow() (time.Time, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.calls[len(f.calls)-1].Filter.LastUpdatedTimes[0]
	return *r.From, *r.To
}

// fakeFactory hands out one fake per endpoint region ("*" serves every
// region) and records the regions asked for.
type fakeFactory struct {
	mu          sync.Mutex
	apis        map[string]EventsAPI
	clientErr   error
	regions     []string
	invalidated int
}

func (f *fakeFactory) Client(_ context.Context, _ Config, region string) (EventsAPI, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.regions = append(f.regions, region)
	if f.clientErr != nil {
		return nil, f.clientErr
	}
	if api, ok := f.apis[region]; ok {
		return api, nil
	}
	if api, ok := f.apis["*"]; ok {
		return api, nil
	}
	return nil, fmt.Errorf("no fake AWS Health for %s", region)
}

func (f *fakeFactory) InvalidateCredentials(Config) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.invalidated++
}

func (f *fakeFactory) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.regions)
}

// fakeDNS answers the CNAME lookup of the global endpoint.
type fakeDNS struct {
	mu     sync.Mutex
	answer string
	err    error
	hosts  []string
}

func (d *fakeDNS) lookup(_ context.Context, host string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hosts = append(d.hosts, host)
	return d.answer, d.err
}

func (d *fakeDNS) set(answer string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.answer, d.err = answer, err
}

func (d *fakeDNS) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.hosts)
}

type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (l *logCapture) fn(level string) func(id, format string, v ...interface{}) {
	return func(id, format string, v ...interface{}) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, level+" "+fmt.Sprintf(format, v...))
	}
}

func (l *logCapture) count(substr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

func (l *logCapture) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// recordingSink collects the packs; failAt makes the n-th call (1-based) fail.
type recordingSink struct {
	mu     sync.Mutex
	packs  []*pack.TagCountPack
	calls  int
	failAt int
	err    error
}

func (s *recordingSink) send(p *pack.TagCountPack) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.failAt > 0 && s.calls == s.failAt {
		return s.err
	}
	s.packs = append(s.packs, p)
	return nil
}

// sent lists the packs as "<eventTypeCode>/<statusCode>".
func (s *recordingSink) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.packs))
	for i, p := range s.packs {
		out[i] = p.Tags.GetString(tagEventTypeCode) + "/" + p.Tags.GetString(tagStatusCode)
	}
	return out
}

func (s *recordingSink) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.packs = nil
}

// healthEvent is an account event of type code (the ARN is derived from it)
// last updated at updated.
func healthEvent(code string, status types.EventStatusCode, updated time.Time) types.Event {
	return types.Event{
		Arn:               aws.String("arn:aws:health:ap-northeast-2::event/EC2/" + code + "/" + code + "_EXAMPLE"),
		Service:           aws.String("EC2"),
		Region:            aws.String("ap-northeast-2"),
		AvailabilityZone:  aws.String("ap-northeast-2a"),
		EventScopeCode:    types.EventScopeCodeAccountSpecific,
		EventTypeCategory: types.EventTypeCategoryScheduledChange,
		EventTypeCode:     aws.String(code),
		StatusCode:        status,
		StartTime:         aws.Time(updated.Add(-time.Hour)),
		LastUpdatedTime:   aws.Time(updated),
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg := DefaultConfig(t.TempDir())
	cfg.Enabled = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test config invalid: %v", err)
	}
	return cfg
}

// newTestCollector resolves the endpoint through dns (us-east-1 unless the
// test changes it).
func newTestCollector(factory ClientFactory, sink Sink, clock *fakeClock, logs *logCapture, dns *fakeDNS) *Collector {
	c := NewCollector(factory, sink)
	c.now = clock.Now
	c.lookupCNAME = dns.lookup
	c.infof, c.warnf, c.errorf = logs.fn("INFO"), logs.fn("WARN"), logs.fn("ERROR")
	return c
}

func usEast1() *fakeDNS {
	return &fakeDNS{answer: "health.us-east-1.amazonaws.com."}
}
