package healthevent

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/health"
	"github.com/aws/aws-sdk-go-v2/service/health/types"
	"github.com/whatap/golib/lang/pack"

	"open-agent/pkg/awsauth"
	"open-agent/tools/util/logutil"
)

const (
	logID = "HEALTH_EVENTS"

	// maxResults is the DescribeEvents page size (the API allows 1-100).
	maxResults = 100
	// maxPagesPerRound stops a nextToken loop. 100 pages are 10,000 events,
	// far more than one account's updates in a window; a round that reaches
	// it fails and keeps its window.
	maxPagesPerRound = 100
	// maxThrottleBackoff caps how long a throttled collector waits.
	maxThrottleBackoff = 15 * time.Minute
	// subscriptionRetry is the wait after SubscriptionRequiredException.
	subscriptionRetry = 15 * time.Minute
	// errorLogEvery limits repeated error lines per error class.
	errorLogEvery = 10 * time.Minute
	// subscriptionLogEvery limits the support plan line: an account state
	// that does not change by itself must not fill the log.
	subscriptionLogEvery = time.Hour
)

// Sink queues one pack for the WhaTap collector. When it fails the round
// stops sending and the window is kept.
type Sink func(p *pack.TagCountPack) error

// Collector runs DescribeEvents rounds and keeps one cursor per role.
type Collector struct {
	factory     ClientFactory
	sink        Sink
	now         func() time.Time
	lookupCNAME lookupCNAMEFunc
	infof       func(id, format string, v ...interface{})
	warnf       func(id, format string, v ...interface{})
	errorf      func(id, format string, v ...interface{})

	cursors   map[string]*cursor
	statePath string
	// persist is false for the dry run: no state file is read or written.
	persist bool
	limiter *logLimiter
	// planLimiter limits the SubscriptionRequiredException line.
	planLimiter *logLimiter
	// region is the endpoint region of the last round, for the change log.
	region string
}

// NewCollector returns a collector that sends through sink and keeps its
// cursors in cfg.StateFile.
func NewCollector(factory ClientFactory, sink Sink) *Collector {
	return &Collector{
		factory:     factory,
		sink:        sink,
		now:         time.Now,
		lookupCNAME: defaultLookupCNAME,
		infof:       logutil.Infof,
		warnf:       logutil.Printf,
		errorf:      logutil.Errorf,
		persist:     true,
		limiter:     newLogLimiter(errorLogEvery),
		planLimiter: newLogLimiter(subscriptionLogEvery),
	}
}

// CycleResult describes one round, for the log and for tests.
type CycleResult struct {
	// Region is the endpoint region and RegionSource where it came from
	// (config, dns or fallback).
	Region       string
	RegionSource string
	Start, End   time.Time
	Pages        int
	Fetched      int
	Duplicates   int
	Queued       int
	// Skipped is set while the collector waits for a backoff.
	Skipped bool
	// Advanced is set when the cursor moved to End.
	Advanced bool
	Err      error
	Class    errorClass
	SendErr  error
	Panic    interface{}
}

// RunCycle reads one window of DescribeEvents, sends the event versions not
// sent before in time order and advances the cursor when the whole window
// was fetched and queued. It recovers from panics so the agent keeps running.
func (c *Collector) RunCycle(ctx context.Context, cfg Config) (res CycleResult) {
	defer func() {
		if r := recover(); r != nil {
			res.Panic = r
			c.errorf(logID, "recovered from a panic during a round; the window is retried next round: %v", r)
		}
	}()
	c.ensureState(cfg.StateFile)
	now := c.now()
	cur := c.cursor(cfg.RoleARN)
	start, end, gapFrom := window(cur.lastEnd, now, cfg)
	res.Start, res.End = start, end
	if now.Before(cur.nextTry) {
		res.Skipped = true
		return res
	}
	if !gapFrom.IsZero() {
		if ok, suppressed := c.limiter.allow("gap", now); ok {
			c.warnf(logID, "the last collected window is older than maxCatchUp=%s; updates between %s and %s are not collected%s",
				cfg.MaxCatchUp, formatTime(gapFrom), formatTime(start), suppressedNote(suppressed))
		}
	}
	res.Region, res.RegionSource = c.endpointRegion(ctx, cfg, now)
	c.noteRegion(res.Region, res.RegionSource)

	api, err := c.factory.Client(ctx, cfg, res.Region)
	if err == nil {
		var events []types.Event
		events, res.Pages, err = fetchWindow(ctx, api, start, end)
		if err == nil {
			res.Fetched = len(events)
			c.send(cfg, cur, events, now, &res)
		}
	}
	if err != nil {
		c.failed(cfg, cur, &res, err, now)
	}
	if (res.Queued > 0 || res.Advanced) && c.persist {
		if err := saveState(c.statePath, c.cursors); err != nil {
			if ok, suppressed := c.limiter.allow("state", now); ok {
				c.errorf(logID, "could not save %s; a restart would fall back to initialLookback: %v%s", c.statePath, err, suppressedNote(suppressed))
			}
		}
	}
	return res
}

// send queues the event versions that were not sent before, in time order
// (DescribeEvents lists the newest update first; the agency sorted by time
// before sending), and advances the cursor when every one was queued.
func (c *Collector) send(cfg Config, cur *cursor, events []types.Event, now time.Time, res *CycleResult) {
	type queuedEvent struct {
		p   *pack.TagCountPack
		key string
	}
	var batch []queuedEvent
	inBatch := make(map[string]bool)
	for _, ev := range events {
		key := eventKey(ev)
		if cur.seen.has(key) || inBatch[key] {
			res.Duplicates++
			continue
		}
		inBatch[key] = true
		batch = append(batch, queuedEvent{p: EventToPack(ev, cfg.AgencyName, now), key: key})
	}
	sort.SliceStable(batch, func(i, j int) bool { return batch[i].p.Time < batch[j].p.Time })
	for i, item := range batch {
		if err := c.sink(item.p); err != nil {
			res.SendErr = err
			if ok, suppressed := c.limiter.allow("send", now); ok {
				c.errorf(logID, "could not queue event packs (%v); %d of %d queued, the rest are fetched again next round%s",
					err, i, len(batch), suppressedNote(suppressed))
			}
			return
		}
		cur.seen.add(item.key, item.p.Time)
		res.Queued++
	}
	c.advance(cfg, cur, res.End)
	res.Advanced = true
	cur.throttled, cur.nextTry = 0, time.Time{}
	if cur.failing {
		cur.failing = false
		c.infof(logID, "DescribeEvents works again (endpoint %s)", res.Region)
	}
}

// advance moves the cursor to end and forgets the versions the next window
// (which starts at end - overlap) cannot return.
func (c *Collector) advance(cfg Config, cur *cursor, end time.Time) {
	cur.lastEnd = end
	cur.seen.pruneBefore(end.Add(-cfg.Overlap).UnixMilli())
}

// failed handles an error of the round. A failed read keeps the window for
// the next round. SubscriptionRequiredException is an account state instead:
// AWS has nothing to give the account until it has a Business or higher
// support plan, so the window moves on, as the agency did, and enabling a
// plan later does not send a backlog of old updates as new records.
func (c *Collector) failed(cfg Config, cur *cursor, res *CycleResult, err error, now time.Time) {
	class := classify(err)
	res.Err, res.Class = err, class
	limiter := c.limiter
	switch class {
	case classThrottled:
		cur.throttled++
		cur.nextTry = now.Add(throttleBackoff(cfg.Interval, cur.throttled))
	case classCredentials:
		c.factory.InvalidateCredentials(cfg)
	case classSubscription:
		c.advance(cfg, cur, res.End)
		res.Advanced = true
		cur.throttled, cur.nextTry = 0, now.Add(subscriptionRetry)
		limiter = c.planLimiter
	}
	cur.failing = true
	kept := "the window from " + formatTime(res.Start) + " is kept"
	if res.Advanced {
		kept = "the window up to " + formatTime(res.End) + " is skipped"
	}
	if ok, suppressed := limiter.allow(class.String(), now); ok {
		c.errorf(logID, "DescribeEvents (endpoint %s) failed [%s]; %s: %s. %s%s",
			res.Region, class, kept, awsauth.MaskAccounts(err.Error()), class.hint(), suppressedNote(suppressed))
	}
}

// noteRegion logs the endpoint region when it is first known and when it
// changes (the client factory then builds a new client).
func (c *Collector) noteRegion(region, source string) {
	if region == c.region {
		return
	}
	if c.region == "" {
		c.infof(logID, "AWS Health endpoint region %s (%s)", region, source)
	} else {
		c.infof(logID, "AWS Health endpoint region changed from %s to %s (%s)", c.region, region, source)
	}
	c.region = region
}

// window returns the next DescribeEvents window [start, end] and, when the
// cursor is older than maxCatchUp, the start of the part that is skipped.
// end is now minus delay (the agency's delay); start is the previous end
// minus overlap, or end minus initialLookback on the first round.
func window(lastEnd, now time.Time, cfg Config) (start, end, skippedFrom time.Time) {
	end = now.Add(-cfg.Delay)
	if lastEnd.IsZero() {
		return end.Add(-cfg.InitialLookback), end, time.Time{}
	}
	start = lastEnd.Add(-cfg.Overlap)
	if floor := end.Add(-cfg.MaxCatchUp); start.Before(floor) {
		return floor, end, start
	}
	if start.After(end) {
		// The clock went back or delay grew; never ask for a window that
		// ends before it starts.
		start = end.Add(-cfg.Overlap)
	}
	return start, end, time.Time{}
}

// fetchWindow reads every page of DescribeEvents for events last updated in
// [start, end] (both inclusive). Like the agency, the filter has only
// lastUpdatedTimes: no service, region or status filter.
func fetchWindow(ctx context.Context, api EventsAPI, start, end time.Time) ([]types.Event, int, error) {
	input := &health.DescribeEventsInput{
		Filter: &types.EventFilter{
			LastUpdatedTimes: []types.DateTimeRange{{From: aws.Time(start), To: aws.Time(end)}},
		},
		MaxResults: aws.Int32(maxResults),
	}
	var events []types.Event
	tokens := make(map[string]bool)
	for page := 1; ; page++ {
		out, err := api.DescribeEvents(ctx, input)
		if err != nil {
			return nil, page - 1, err
		}
		if out == nil {
			return nil, page, errors.New("DescribeEvents returned an empty response")
		}
		events = append(events, out.Events...)
		token := aws.ToString(out.NextToken)
		if token == "" {
			return events, page, nil
		}
		if tokens[token] {
			return nil, page, fmt.Errorf("DescribeEvents repeated a nextToken on page %d", page)
		}
		if page >= maxPagesPerRound {
			return nil, page, fmt.Errorf("DescribeEvents returned more than %d pages (%d events) for one window; the window is retried", maxPagesPerRound, len(events))
		}
		tokens[token] = true
		next := *input
		next.NextToken = aws.String(token)
		input = &next
	}
}

func throttleBackoff(interval time.Duration, failures int) time.Duration {
	if failures > 4 {
		failures = 4
	}
	backoff := interval << uint(failures)
	if backoff > maxThrottleBackoff {
		backoff = maxThrottleBackoff
	}
	return backoff
}

func (c *Collector) cursor(roleARN string) *cursor {
	key := cursorKey(roleARN)
	cur, ok := c.cursors[key]
	if !ok {
		cur = newCursor()
		c.cursors[key] = cur
	}
	return cur
}

// ensureState loads the cursors once per state file path.
func (c *Collector) ensureState(path string) {
	if c.cursors != nil && c.statePath == path {
		return
	}
	if !c.persist {
		c.cursors, c.statePath = make(map[string]*cursor), path
		return
	}
	cursors, err := loadState(path)
	if err != nil {
		c.errorf(logID, "state file unreadable, collection starts with initialLookback: %v", err)
		if moved, mvErr := quarantineState(path, c.now()); mvErr == nil {
			c.warnf(logID, "moved the unreadable state file to %s", moved)
		}
		cursors = make(map[string]*cursor)
	} else if len(cursors) > 0 {
		c.infof(logID, "resuming %d cursor(s) from %s", len(cursors), path)
	}
	c.cursors, c.statePath = cursors, path
}

// logLimiter lets one line per key through every period and counts the rest.
type logLimiter struct {
	every      time.Duration
	last       map[string]time.Time
	suppressed map[string]int
}

func newLogLimiter(every time.Duration) *logLimiter {
	return &logLimiter{every: every, last: make(map[string]time.Time), suppressed: make(map[string]int)}
}

func (l *logLimiter) allow(key string, now time.Time) (bool, int) {
	if last, ok := l.last[key]; ok && now.Sub(last) < l.every && now.Sub(last) >= 0 {
		l.suppressed[key]++
		return false, 0
	}
	n := l.suppressed[key]
	l.last[key] = now
	l.suppressed[key] = 0
	return true, n
}

func suppressedNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" (%d similar messages suppressed)", n)
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// describe renders a round for the INFO log.
func (r CycleResult) describe() string {
	switch {
	case r.Skipped:
		return "no request this round (waiting for a backoff)"
	case r.Err != nil:
		return fmt.Sprintf("round failed [%s] (endpoint %s)", r.Class, r.Region)
	}
	return fmt.Sprintf("queued %d event pack(s) [endpoint %s (%s), %d event(s) in the window, %d already sent]",
		r.Queued, r.Region, r.RegionSource, r.Fetched, r.Duplicates)
}
