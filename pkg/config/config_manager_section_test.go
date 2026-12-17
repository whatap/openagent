package config

import (
	"reflect"
	"testing"

	"gopkg.in/yaml.v2"
)

func TestGetOpenAgentSection(t *testing.T) {
	var parsed map[string]interface{}
	doc := `
features:
  openAgent:
    enabled: false
    targets: []
    awsRdsEvents:
      enabled: true
      regions: [ap-northeast-2, us-east-1]
      interval: 60s
`
	if err := yaml.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatal(err)
	}
	cm := &ConfigManager{config: parsed}

	want := map[string]interface{}{
		"enabled":  true,
		"regions":  []interface{}{"ap-northeast-2", "us-east-1"},
		"interval": "60s",
	}
	// The section carries its own enabled flag; openAgent.enabled does not gate it.
	if got := cm.GetOpenAgentSection("awsRdsEvents"); !reflect.DeepEqual(got, want) {
		t.Fatalf("section = %#v, want %#v", got, want)
	}
	if got := cm.GetOpenAgentSection("absent"); got != nil {
		t.Fatalf("absent section = %#v", got)
	}
	if got := (&ConfigManager{}).GetOpenAgentSection("awsRdsEvents"); got != nil {
		t.Fatalf("empty configuration = %#v", got)
	}
}

// awsHealthEvents is read through the same path; omitted, explicitly false and
// enabled come back as written, and each section stays separate.
func TestGetOpenAgentSectionHealthEvents(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want map[string]interface{}
	}{
		{"omitted", `
features:
  openAgent:
    enabled: true
    targets: []
    awsRdsEvents:
      enabled: true
`, nil},
		{"explicitly false", `
features:
  openAgent:
    awsHealthEvents:
      enabled: false
`, map[string]interface{}{"enabled": false}},
		{"enabled", `
features:
  openAgent:
    enabled: false
    awsRdsEvents:
      enabled: false
    awsHealthEvents:
      enabled: true
      region: us-east-1
      delay: 3m
`, map[string]interface{}{"enabled": true, "region": "us-east-1", "delay": "3m"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var parsed map[string]interface{}
			if err := yaml.Unmarshal([]byte(tc.doc), &parsed); err != nil {
				t.Fatal(err)
			}
			cm := &ConfigManager{config: parsed}
			got := cm.GetOpenAgentSection("awsHealthEvents")
			if tc.want == nil {
				if got != nil {
					t.Fatalf("section = %#v, want nil", got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("section = %#v, want %#v", got, tc.want)
			}
		})
	}
}
