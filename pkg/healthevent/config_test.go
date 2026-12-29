package healthevent

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v2"
)

// sectionFromYAML parses a scrape_config.yaml document the way ConfigManager
// does (yaml.v2) and returns features.openAgent.awsHealthEvents.
func sectionFromYAML(t *testing.T, doc string) map[string]interface{} {
	t.Helper()
	var parsed map[string]interface{}
	if err := yaml.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("yaml: %v", err)
	}
	features, _ := parsed["features"].(map[interface{}]interface{})
	openAgent, _ := features["openAgent"].(map[interface{}]interface{})
	section, _ := stringKeys(openAgent[SectionName]).(map[string]interface{})
	return section
}

func TestParseConfigIsOffByDefault(t *testing.T) {
	home := t.TempDir()
	cases := map[string]map[string]interface{}{
		"no section":       sectionFromYAML(t, "features:\n  openAgent:\n    enabled: true\n    targets: []\n"),
		"enabled missing":  sectionFromYAML(t, "features:\n  openAgent:\n    awsHealthEvents:\n      region: us-east-1\n"),
		"enabled false":    sectionFromYAML(t, "features:\n  openAgent:\n    awsHealthEvents:\n      enabled: false\n      region: us-east-1\n"),
		"disabled ignores": {"enabled": false, "regoin": "typo", "interval": "nonsense"},
	}
	for name, section := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseConfig(section, home)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Enabled {
				t.Fatal("collector enabled without enabled: true")
			}
		})
	}
	if sectionFromYAML(t, "features:\n  openAgent:\n    enabled: true\n") != nil {
		t.Fatal("an omitted section must read as nil")
	}
}

func TestParseConfigDefaults(t *testing.T) {
	home := t.TempDir()
	cfg, err := ParseConfig(sectionFromYAML(t, `
features:
  openAgent:
    enabled: true
    awsHealthEvents:
      enabled: true
`), home)
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Enabled:         true,
		Interval:        60 * time.Second,
		Delay:           3 * time.Minute,
		AgencyName:      "openagent",
		Overlap:         5 * time.Minute,
		InitialLookback: 10 * time.Minute,
		MaxCatchUp:      24 * time.Hour,
		StateFile:       filepath.Join(home, "health_events_state.json"),
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("defaults\n got %+v\nwant %+v", cfg, want)
	}
}

func TestParseConfigAllKeys(t *testing.T) {
	home := t.TempDir()
	cfg, err := ParseConfig(sectionFromYAML(t, `
features:
  openAgent:
    awsHealthEvents:
      enabled: true
      roleArn: arn:aws:iam::111122223333:role/WhatapHealthEvents
      externalId: whatap-external-id
      region: us-east-2
      interval: 90s
      delay: 0
      agencyName: aws.health
      overlap: 120
      initialLookback: 6h
      maxCatchUp: 48h
      stateFile: state/health.json
`), home)
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Enabled:         true,
		RoleARN:         "arn:aws:iam::111122223333:role/WhatapHealthEvents",
		ExternalID:      "whatap-external-id",
		Region:          "us-east-2",
		Interval:        90 * time.Second,
		Delay:           0,
		AgencyName:      "aws.health",
		Overlap:         2 * time.Minute,
		InitialLookback: 6 * time.Hour,
		MaxCatchUp:      48 * time.Hour,
		StateFile:       filepath.Join(home, "state", "health.json"),
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("parsed\n got %+v\nwant %+v", cfg, want)
	}
	cfg, err = ParseConfig(map[string]interface{}{"enabled": "true", "stateFile": "/var/lib/openagent/health.json"}, home)
	if err != nil || cfg.StateFile != "/var/lib/openagent/health.json" {
		t.Fatalf("absolute state path: %+v %v", cfg, err)
	}
}

func TestParseConfigRejectsInvalidSettings(t *testing.T) {
	cases := []struct {
		name   string
		key    string
		value  interface{}
		expect string
	}{
		{"bad region", "region", "Seoul", "not an AWS region"},
		{"bad role", "roleArn", "arn:aws:iam::123:user/someone", "roleArn"},
		{"external id without role", "externalId", "abc123", "needs roleArn"},
		{"interval too short", "interval", "5s", "interval"},
		{"negative delay", "delay", "-1m", "delay"},
		{"delay too long", "delay", "2h", "delay"},
		{"bad duration", "overlap", "five minutes", "overlap"},
		{"overlap too long", "overlap", "2h", "overlap"},
		{"lookback beyond retention", "initialLookback", "2160h", "initialLookback"},
		{"catch-up beyond retention", "maxCatchUp", "2160h", "maxCatchUp"},
		{"catch-up below interval", "maxCatchUp", "30s", "maxCatchUp"},
		{"empty agency", "agencyName", " ", "agencyName"},
		{"unknown key", "regions", []interface{}{"us-east-1"}, "unknown keys regions"},
		{"enabled not boolean", "enabled", "maybe", "enabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			section := map[string]interface{}{"enabled": true}
			section[tc.key] = tc.value
			cfg, err := ParseConfig(section, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.expect) {
				t.Fatalf("error = %v, want one mentioning %q", err, tc.expect)
			}
			if cfg.Enabled {
				t.Fatal("an invalid configuration must leave the collector off")
			}
		})
	}
	// The longest windows AWS Health can still answer are accepted.
	if _, err := ParseConfig(map[string]interface{}{"enabled": true, "initialLookback": "2159h", "maxCatchUp": "2159h"}, t.TempDir()); err != nil {
		t.Fatalf("2159h rejected: %v", err)
	}
}

func TestValidationAndSummaryHideAccountAndExternalID(t *testing.T) {
	section := map[string]interface{}{
		"enabled":    true,
		"roleArn":    "arn:aws:iam::111122223333:role/Whatap",
		"externalId": "secret-external-id",
	}
	cfg, err := ParseConfig(section, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	summary := cfg.summary()
	if strings.Contains(summary, "111122223333") || strings.Contains(summary, "secret-external-id") {
		t.Fatalf("summary leaks the account or external ID: %s", summary)
	}
	if !strings.Contains(summary, "arn:aws:iam::<account>:role/Whatap") || !strings.Contains(summary, "externalId set") || !strings.Contains(summary, "region=auto (global.health.amazonaws.com)") {
		t.Fatalf("summary = %s", summary)
	}
	section["roleArn"] = "arn:aws:iam::111122223333:user/not-a-role"
	if _, err := ParseConfig(section, t.TempDir()); err == nil || strings.Contains(err.Error(), "111122223333") {
		t.Fatalf("validation error should not echo the ARN: %v", err)
	}
}
