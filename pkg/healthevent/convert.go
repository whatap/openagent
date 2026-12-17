package healthevent

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/health/types"
	"github.com/whatap/golib/lang/pack"
)

// Category is the TagCountPack category the agency used for AWS Health events.
const Category = "aws_healthapi"

// Tag and field names, in the order the agency put them (agency last).
const (
	tagArn               = "arn"
	tagService           = "service"
	tagRegion            = "region"
	tagAvailabilityZone  = "availabilityZone"
	tagEventScopeCode    = "eventScopeCode"
	tagEventTypeCategory = "eventTypeCategory"
	tagEventTypeCode     = "eventTypeCode"
	tagStatusCode        = "statusCode"
	tagAgency            = "agency"

	fieldStart           = "start"
	fieldEnd             = "end"
	fieldLastUpdatedTime = "lastUpdatedTime"
)

// EventToPack converts one AWS Health event into the agency's pack (its
// per-event conversion plus the agency tag it added before sending):
//
//   - time is lastUpdatedTime in milliseconds, or now when it is missing;
//   - tags, in this order: arn, service, region, availabilityZone,
//     eventScopeCode, eventTypeCategory, eventTypeCode, statusCode, agency.
//     A missing value becomes an empty text, which is what the agency wrote
//     for a Java null;
//   - fields start, end and lastUpdatedTime in milliseconds as long
//     (DecimalValue) values, the agency's t.put(String, long). A field whose
//     time is missing is left out, as the agency did.
//
// Insertion order matters: MapValue keeps it and the tag hash is computed
// over the serialized tags.
func EventToPack(ev types.Event, agencyName string, now time.Time) *pack.TagCountPack {
	p := pack.NewTagCountPack()
	p.Category = Category
	if ev.LastUpdatedTime != nil {
		p.Time = ev.LastUpdatedTime.UnixMilli()
	} else {
		p.Time = now.UnixMilli()
	}
	p.PutTag(tagArn, aws.ToString(ev.Arn))
	p.PutTag(tagService, aws.ToString(ev.Service))
	p.PutTag(tagRegion, aws.ToString(ev.Region))
	p.PutTag(tagAvailabilityZone, aws.ToString(ev.AvailabilityZone))
	p.PutTag(tagEventScopeCode, string(ev.EventScopeCode))
	p.PutTag(tagEventTypeCategory, string(ev.EventTypeCategory))
	p.PutTag(tagEventTypeCode, aws.ToString(ev.EventTypeCode))
	p.PutTag(tagStatusCode, string(ev.StatusCode))
	p.PutTag(tagAgency, agencyName)
	if ev.StartTime != nil {
		p.Put(fieldStart, ev.StartTime.UnixMilli())
	}
	if ev.EndTime != nil {
		p.Put(fieldEnd, ev.EndTime.UnixMilli())
	}
	if ev.LastUpdatedTime != nil {
		p.Put(fieldLastUpdatedTime, ev.LastUpdatedTime.UnixMilli())
	}
	return p
}

// eventKey identifies one version of an event across overlapping windows:
// the ARN and what AWS changes when it updates the event (lastUpdatedTime,
// statusCode, start and end). A re-read of the same version is skipped; a
// later update has a new key and is sent again, as the agency sent every
// update. The hash keeps the state file small.
func eventKey(ev types.Event) string {
	h := sha256.New()
	parts := []string{
		aws.ToString(ev.Arn),
		millisOrDash(ev.LastUpdatedTime),
		string(ev.StatusCode),
		millisOrDash(ev.StartTime),
		millisOrDash(ev.EndTime),
	}
	for _, part := range parts {
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func millisOrDash(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return strconv.FormatInt(t.UnixMilli(), 10)
}
