package healthevent

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	// GlobalEndpoint is the AWS Health global endpoint. Its CNAME names the
	// active regional endpoint, for example health.us-east-1.amazonaws.com
	// (the other one is passive and only eventually consistent).
	GlobalEndpoint = "global.health.amazonaws.com"
	// FallbackRegion is used when the CNAME cannot be read. It is the
	// default active region of AWS Health.
	FallbackRegion = "us-east-1"

	dnsTimeout = 5 * time.Second
)

// Where the endpoint region of a round came from.
const (
	regionFromConfig   = "config"
	regionFromDNS      = "dns"
	regionFromFallback = "fallback"
)

// lookupCNAMEFunc resolves the canonical name of host. The agent uses
// net.DefaultResolver.LookupCNAME; tests replace it.
type lookupCNAMEFunc func(ctx context.Context, host string) (string, error)

// regionFromCNAME reads the region from the CNAME target of the global
// endpoint: the second label, as the agency and AWS's own samples do
// (health.us-east-1.amazonaws.com. -> us-east-1). Anything that is not a
// region name there (for example the global name itself, when there is no
// CNAME) is rejected.
func regionFromCNAME(name string) (string, bool) {
	labels := strings.Split(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), "."), ".")
	if len(labels) < 3 || !regionPattern.MatchString(labels[1]) {
		return "", false
	}
	return labels[1], true
}

// endpointRegion picks the AWS Health endpoint region of this round: the
// configured region, else the active region from the global endpoint's CNAME
// (looked up every round, like the agency), else us-east-1. The client
// factory builds a new client when the region changes.
func (c *Collector) endpointRegion(ctx context.Context, cfg Config, now time.Time) (region, source string) {
	if cfg.Region != "" {
		return cfg.Region, regionFromConfig
	}
	lookupCtx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	name, err := c.lookupCNAME(lookupCtx, GlobalEndpoint)
	if err == nil {
		if region, ok := regionFromCNAME(name); ok {
			return region, regionFromDNS
		}
		err = fmt.Errorf("unexpected canonical name %q", name)
	}
	if ok, suppressed := c.limiter.allow("dns", now); ok {
		c.warnf(logID, "could not read the active AWS Health region from %s (%v); using %s%s",
			GlobalEndpoint, err, FallbackRegion, suppressedNote(suppressed))
	}
	return FallbackRegion, regionFromFallback
}

// defaultLookupCNAME is the system resolver. With the pure Go resolver
// (static Linux builds) and with cgo it returns the target of the first
// CNAME record, which is what the agency read.
func defaultLookupCNAME(ctx context.Context, host string) (string, error) {
	return net.DefaultResolver.LookupCNAME(ctx, host)
}
