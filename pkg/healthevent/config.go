// Package healthevent polls the AWS Health API (DescribeEvents) and sends
// every event as a TagCountPack in the shape the WhaTap agency (cloud
// monitoring collector, service aws.health) produced (category
// aws_healthapi), so alert rules written for the agency keep working.
package healthevent

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"open-agent/pkg/awsauth"
)

// SectionName is the key of the settings under features.openAgent in
// scrape_config.yaml.
const SectionName = "awsHealthEvents"

const (
	// DefaultInterval is the time between two DescribeEvents rounds. It is
	// the RDS event collector's value. The agency ran every 30 seconds but
	// moved its window in 5-minute steps, so it called AWS once per 5
	// minutes; one call a minute (one page when nothing changed) is cheap and
	// brings an update to WhaTap about delay+interval after AWS records it.
	DefaultInterval = 60 * time.Second
	// DefaultDelay keeps the end of every window this far behind now, like
	// the agency's delay (3 minutes): an update can show up in DescribeEvents
	// a little after its lastUpdatedTime.
	DefaultDelay = 3 * time.Minute
	// DefaultOverlap re-reads the end of the previous window (RDS collector
	// value) for updates that show up even later than delay; what was already
	// sent is skipped by the de-duplication keys.
	DefaultOverlap = 5 * time.Minute
	// DefaultInitialLookback is how far the very first round looks back. It
	// is short on purpose (the agency read 6 hours): events the agency
	// already sent, or old updates, must not raise new alerts after a switch.
	DefaultInitialLookback = 10 * time.Minute
	// DefaultMaxCatchUp bounds the window after a long stop: older updates
	// are skipped (and logged) instead of being sent hours late.
	DefaultMaxCatchUp = 24 * time.Hour
	// DefaultAgencyName is the value of the agency tag (same default as the
	// RDS collector). The agency put its service id there; set "aws.health"
	// to send exactly the agency's tags.
	DefaultAgencyName = "openagent"
	// DefaultStateFileName is created in the OpenAgent home directory.
	DefaultStateFileName = "health_events_state.json"

	minInterval = 10 * time.Second
	maxOverlap  = time.Hour
	maxDelay    = time.Hour
	// healthEventRetention is how long AWS Health keeps events.
	healthEventRetention = 90 * 24 * time.Hour
	// maxLookback is the oldest window start the collector asks for, one hour
	// inside the retention like the RDS collector, so a request never races
	// the retention boundary.
	maxLookback = healthEventRetention - time.Hour
)

// Config is the parsed features.openAgent.awsHealthEvents section.
type Config struct {
	Enabled    bool
	RoleARN    string
	ExternalID string
	// Region is the AWS Health endpoint region. Empty means: the region that
	// global.health.amazonaws.com points to, us-east-1 when that fails.
	Region          string
	Interval        time.Duration
	Delay           time.Duration
	AgencyName      string
	Overlap         time.Duration
	InitialLookback time.Duration
	MaxCatchUp      time.Duration
	StateFile       string
}

var regionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

var knownKeys = map[string]bool{
	"enabled":         true,
	"roleArn":         true,
	"externalId":      true,
	"region":          true,
	"interval":        true,
	"delay":           true,
	"agencyName":      true,
	"overlap":         true,
	"initialLookback": true,
	"maxCatchUp":      true,
	"stateFile":       true,
}

// DefaultConfig returns the disabled configuration with every default set.
// home is the OpenAgent home directory ($WHATAP_OPEN_HOME, "." when empty).
func DefaultConfig(home string) Config {
	if home == "" {
		home = "."
	}
	return Config{
		Interval:        DefaultInterval,
		Delay:           DefaultDelay,
		AgencyName:      DefaultAgencyName,
		Overlap:         DefaultOverlap,
		InitialLookback: DefaultInitialLookback,
		MaxCatchUp:      DefaultMaxCatchUp,
		StateFile:       filepath.Join(home, DefaultStateFileName),
	}
}

// ParseConfig reads the awsHealthEvents section. A missing section, or one
// whose enabled is not true, gives a disabled configuration and the other
// keys are not checked. An enabled section is fully validated.
func ParseConfig(section map[string]interface{}, home string) (Config, error) {
	cfg := DefaultConfig(home)
	if section == nil {
		return cfg, nil
	}
	enabled, err := boolValue(section["enabled"])
	if err != nil {
		return cfg, fmt.Errorf("enabled: %v", err)
	}
	if !enabled {
		return cfg, nil
	}
	cfg, err = parseFields(section, home)
	if err != nil {
		return DefaultConfig(home), err
	}
	cfg.Enabled = true
	if err := cfg.Validate(); err != nil {
		cfg.Enabled = false
		return cfg, err
	}
	return cfg, nil
}

// parseFields converts every known key without the enabled gate and without
// validation, so the dry run can apply command-line overrides first.
func parseFields(section map[string]interface{}, home string) (Config, error) {
	cfg := DefaultConfig(home)
	if section == nil {
		return cfg, nil
	}
	var unknown []string
	for key := range section {
		if !knownKeys[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return cfg, fmt.Errorf("unknown keys %s (allowed: enabled, roleArn, externalId, region, interval, delay, agencyName, overlap, initialLookback, maxCatchUp, stateFile)", strings.Join(unknown, ", "))
	}
	var err error
	if cfg.Enabled, err = boolValue(section["enabled"]); err != nil {
		return cfg, fmt.Errorf("enabled: %v", err)
	}
	if cfg.RoleARN, err = stringValue(section["roleArn"]); err != nil {
		return cfg, fmt.Errorf("roleArn: %v", err)
	}
	if cfg.ExternalID, err = stringValue(section["externalId"]); err != nil {
		return cfg, fmt.Errorf("externalId: %v", err)
	}
	if cfg.Region, err = stringValue(section["region"]); err != nil {
		return cfg, fmt.Errorf("region: %v", err)
	}
	durations := []struct {
		key    string
		target *time.Duration
	}{
		{"interval", &cfg.Interval},
		{"delay", &cfg.Delay},
		{"overlap", &cfg.Overlap},
		{"initialLookback", &cfg.InitialLookback},
		{"maxCatchUp", &cfg.MaxCatchUp},
	}
	for _, d := range durations {
		raw, ok := section[d.key]
		if !ok || raw == nil {
			continue
		}
		if *d.target, err = durationValue(raw); err != nil {
			return cfg, fmt.Errorf("%s: %v", d.key, err)
		}
	}
	if raw, ok := section["agencyName"]; ok && raw != nil {
		if cfg.AgencyName, err = stringValue(raw); err != nil {
			return cfg, fmt.Errorf("agencyName: %v", err)
		}
	}
	if raw, ok := section["stateFile"]; ok && raw != nil {
		path, err := stringValue(raw)
		if err != nil {
			return cfg, fmt.Errorf("stateFile: %v", err)
		}
		if path != "" {
			cfg.StateFile = resolvePath(home, path)
		}
	}
	return cfg, nil
}

// Validate checks the values an enabled collector needs. Messages never echo
// the role ARN or the external ID.
func (c Config) Validate() error {
	if c.Region != "" && !regionPattern.MatchString(c.Region) {
		return fmt.Errorf("region: %q is not an AWS region name (leave it empty to follow global.health.amazonaws.com)", c.Region)
	}
	if err := awsauth.ValidateRole(c.RoleARN, c.ExternalID); err != nil {
		return err
	}
	if c.Interval < minInterval {
		return fmt.Errorf("interval: must be at least %s", minInterval)
	}
	if c.Delay < 0 || c.Delay > maxDelay {
		return fmt.Errorf("delay: must be between 0s and %s", maxDelay)
	}
	if c.Overlap < 0 || c.Overlap > maxOverlap {
		return fmt.Errorf("overlap: must be between 0s and %s", maxOverlap)
	}
	if c.InitialLookback <= 0 || c.InitialLookback > maxLookback {
		return fmt.Errorf("initialLookback: must be greater than 0s and at most 2159h (AWS Health keeps events for 90 days)")
	}
	if c.MaxCatchUp < c.Interval || c.MaxCatchUp > maxLookback {
		return fmt.Errorf("maxCatchUp: must be between interval and 2159h (AWS Health keeps events for 90 days)")
	}
	if strings.TrimSpace(c.AgencyName) == "" {
		return fmt.Errorf("agencyName: must not be empty")
	}
	if c.StateFile == "" {
		return fmt.Errorf("stateFile: must not be empty")
	}
	return nil
}

// summary describes the effective configuration for the log. The account in
// the role ARN and the external ID are not printed.
func (c Config) summary() string {
	role := "default credential chain"
	if c.RoleARN != "" {
		role = "assume " + awsauth.MaskAccounts(c.RoleARN)
		if c.ExternalID != "" {
			role += " (externalId set)"
		}
	}
	region := c.Region
	if region == "" {
		region = "auto (" + GlobalEndpoint + ")"
	}
	return fmt.Sprintf("region=%s credentials=%s interval=%s delay=%s overlap=%s initialLookback=%s maxCatchUp=%s agencyName=%s stateFile=%s",
		region, role, c.Interval, c.Delay, c.Overlap, c.InitialLookback, c.MaxCatchUp, c.AgencyName, c.StateFile)
}

func resolvePath(home, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	if home == "" {
		home = "."
	}
	return filepath.Join(home, path)
}

func boolValue(raw interface{}) (bool, error) {
	switch v := raw.(type) {
	case nil:
		return false, nil
	case bool:
		return v, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true":
			return true, nil
		case "false", "":
			return false, nil
		}
	}
	return false, fmt.Errorf("expected true or false, got %v", raw)
}

func stringValue(raw interface{}) (string, error) {
	switch v := raw.(type) {
	case nil:
		return "", nil
	case string:
		return strings.TrimSpace(v), nil
	}
	return "", fmt.Errorf("expected a string, got %T", raw)
}

// durationValue accepts a Go duration string ("60s", "5m", "24h") or a number
// of seconds.
func durationValue(raw interface{}) (time.Duration, error) {
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if seconds, err := strconv.ParseInt(s, 10, 64); err == nil {
			return time.Duration(seconds) * time.Second, nil
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("expected a duration such as 60s, 5m or 24h, got %q", v)
		}
		return d, nil
	case int:
		return time.Duration(v) * time.Second, nil
	case int64:
		return time.Duration(v) * time.Second, nil
	case float64:
		return time.Duration(v * float64(time.Second)), nil
	}
	return 0, fmt.Errorf("expected a duration such as 60s, got %T", raw)
}
