package healthevent

import (
	"reflect"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/health/types"
	"github.com/whatap/golib/lang/pack"
	"github.com/whatap/golib/lang/value"
)

type kv struct {
	key   string
	value interface{}
}

// ordered lists a MapValue in insertion (wire) order with the Go value of
// each entry: string for TextValue (the agency's tags.put(String, String))
// and int64 for DecimalValue (its t.put(String, long)). Any other value type
// fails the test.
func ordered(t *testing.T, m *value.MapValue) []kv {
	t.Helper()
	var out []kv
	keys := m.Keys()
	for keys.HasMoreElements() {
		key := keys.NextString()
		switch v := m.Get(key).(type) {
		case *value.TextValue:
			out = append(out, kv{key, v.Val})
		case *value.DecimalValue:
			out = append(out, kv{key, v.Val})
		default:
			t.Fatalf("%s is %T, want a TextValue or a DecimalValue", key, v)
		}
	}
	return out
}

func TestEventToPackMatchesAgencyFormat(t *testing.T) {
	start := time.Date(2026, 11, 24, 22, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 25, 1, 30, 0, 0, time.UTC)
	updated := time.Date(2026, 11, 25, 2, 58, 1, 123456789, time.UTC)
	ev := types.Event{
		Arn:               aws.String("arn:aws:health:ap-northeast-2::event/EC2/AWS_EC2_OPERATIONAL_ISSUE/AWS_EC2_OPERATIONAL_ISSUE_EXAMPLE"),
		Service:           aws.String("EC2"),
		Region:            aws.String("ap-northeast-2"),
		AvailabilityZone:  aws.String("ap-northeast-2a"),
		EventScopeCode:    types.EventScopeCodePublic,
		EventTypeCategory: types.EventTypeCategoryIssue,
		EventTypeCode:     aws.String("AWS_EC2_OPERATIONAL_ISSUE"),
		StatusCode:        types.EventStatusCodeClosed,
		StartTime:         aws.Time(start),
		EndTime:           aws.Time(end),
		LastUpdatedTime:   aws.Time(updated),
		// Not part of the agency's pack.
		Actionability: types.EventActionabilityInformational,
		Personas:      []types.EventPersona{types.EventPersonaOperations},
	}
	p := EventToPack(ev, "aws.health", t0)
	if p.Category != "aws_healthapi" {
		t.Fatalf("category = %q", p.Category)
	}
	if p.Time != updated.UnixMilli() || p.Time != 1795575481123 {
		t.Fatalf("time = %d, want lastUpdatedTime in ms (%d)", p.Time, updated.UnixMilli())
	}
	wantTags := []kv{
		{"arn", "arn:aws:health:ap-northeast-2::event/EC2/AWS_EC2_OPERATIONAL_ISSUE/AWS_EC2_OPERATIONAL_ISSUE_EXAMPLE"},
		{"service", "EC2"},
		{"region", "ap-northeast-2"},
		{"availabilityZone", "ap-northeast-2a"},
		{"eventScopeCode", "PUBLIC"},
		{"eventTypeCategory", "issue"},
		{"eventTypeCode", "AWS_EC2_OPERATIONAL_ISSUE"},
		{"statusCode", "closed"},
		{"agency", "aws.health"},
	}
	if got := ordered(t, p.Tags); !reflect.DeepEqual(got, wantTags) {
		t.Fatalf("tags\n got %v\nwant %v", got, wantTags)
	}
	wantFields := []kv{
		{"start", start.UnixMilli()},
		{"end", end.UnixMilli()},
		{"lastUpdatedTime", updated.UnixMilli()},
	}
	if got := ordered(t, p.Data); !reflect.DeepEqual(got, wantFields) {
		t.Fatalf("fields\n got %v\nwant %v", got, wantFields)
	}
	// The identity is stamped by the sink, never by the conversion.
	if p.Pcode != 0 || p.Oid != 0 {
		t.Fatalf("conversion set pcode/oid: %d/%d", p.Pcode, p.Oid)
	}
}

func TestEventToPackMissingValues(t *testing.T) {
	now := t0.Add(123 * time.Millisecond)
	// Java null tags are empty texts; a null time is no field at all; without
	// lastUpdatedTime the pack time is now.
	p := EventToPack(types.Event{Arn: aws.String("arn:aws:health:us-east-1::event/X/Y/Z")}, "openagent", now)
	wantTags := []kv{
		{"arn", "arn:aws:health:us-east-1::event/X/Y/Z"},
		{"service", ""}, {"region", ""}, {"availabilityZone", ""},
		{"eventScopeCode", ""}, {"eventTypeCategory", ""}, {"eventTypeCode", ""}, {"statusCode", ""},
		{"agency", "openagent"},
	}
	if got := ordered(t, p.Tags); !reflect.DeepEqual(got, wantTags) {
		t.Fatalf("tags\n got %v\nwant %v", got, wantTags)
	}
	if p.Data.Size() != 0 || p.Time != now.UnixMilli() {
		t.Fatalf("fields %v time %d; want no fields and time = now", ordered(t, p.Data), p.Time)
	}

	// Only the times that are present become fields, in the agency's order.
	updated := t0.Add(-time.Minute)
	p = EventToPack(types.Event{StartTime: aws.Time(t0.Add(-time.Hour)), LastUpdatedTime: aws.Time(updated)}, "openagent", now)
	want := []kv{{"start", t0.Add(-time.Hour).UnixMilli()}, {"lastUpdatedTime", updated.UnixMilli()}}
	if got := ordered(t, p.Data); !reflect.DeepEqual(got, want) || p.Time != updated.UnixMilli() {
		t.Fatalf("fields %v time %d", got, p.Time)
	}
}

func TestEventPackSurvivesWireRoundTrip(t *testing.T) {
	p := EventToPack(healthEvent("AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED", types.EventStatusCodeUpcoming, t0), "openagent", t0)
	p.Pcode, p.Oid = 42, 7
	decoded, ok := pack.ToPack(pack.ToBytesPack(p)).(*pack.TagCountPack)
	if !ok {
		t.Fatal("did not decode as a TagCountPack")
	}
	if decoded.Category != Category || decoded.Time != t0.UnixMilli() || decoded.Pcode != 42 || decoded.Oid != 7 {
		t.Fatalf("decoded header %+v", decoded.AbstractPack)
	}
	if got, want := ordered(t, decoded.Tags), ordered(t, p.Tags); !reflect.DeepEqual(got, want) {
		t.Fatalf("tags changed on the wire\n got %v\nwant %v", got, want)
	}
	if got, want := ordered(t, decoded.Data), ordered(t, p.Data); !reflect.DeepEqual(got, want) {
		t.Fatalf("fields changed on the wire\n got %v\nwant %v", got, want)
	}
}

func TestEventKeyIdentifiesTheVersion(t *testing.T) {
	a := healthEvent("AWS_RDS_MAINTENANCE_SCHEDULED", types.EventStatusCodeUpcoming, t0)
	same := a
	same.Region = aws.String("us-west-2") // not part of the version
	if eventKey(a) != eventKey(same) {
		t.Fatal("the same version must share a key")
	}
	// Each variant differs from a in one field only.
	updated, status, started, ended, other := a, a, a, a, a
	updated.LastUpdatedTime = aws.Time(t0.Add(time.Millisecond))
	status.StatusCode = types.EventStatusCodeOpen
	started.StartTime = aws.Time(t0)
	ended.EndTime = aws.Time(t0)
	other.Arn = aws.String("arn:aws:health:ap-northeast-2::event/RDS/AWS_RDS_MAINTENANCE_SCHEDULED/OTHER")
	for name, v := range map[string]types.Event{"lastUpdatedTime": updated, "statusCode": status, "startTime": started, "endTime": ended, "arn": other} {
		if eventKey(v) == eventKey(a) {
			t.Fatalf("a different %s shares the key", name)
		}
	}
}
