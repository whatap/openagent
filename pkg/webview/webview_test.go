package webview

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v2"
)

const sample = `
features:
  openAgent:
    enabled: true
    targets:
    - targetName: azure-exporter
      type: StaticEndpoints
      endpoints:
      - address: "http://user:SECRET1@localhost:9276"
        path: /metrics?token=SECRET2&module=x
        interval: 60s
        params: {key: [SECRET3], name: [SECRET4], interval: [SECRET5], pin: [90210]}
        headers: {X-Api-Key: SECRET6}
        basicAuth:
          username: {name: login-secret, key: user}
          password: SECRET7
          passwordFile: /etc/pass
        authorization: {type: Bearer, credentials: SECRET8, credentialsEnv: SCRAPE_TOKEN}
        tlsConfig: {insecureSkipVerify: true, caFile: /etc/ca.pem, clientKeyData: SECRET9}
        metricRelabelConfigs:
        - {source_labels: [__name__], regex: "azure_.*", action: keep}
      selector:
        matchLabels: {app: web}
        matchExpressions: [{key: tier, operator: In, values: [front]}]
    custom: {key: SECRET10, name: SECRET11, count: 424242}
    awsRdsEvents: {enabled: true, regions: [ap-northeast-2], roleArn: SECRET12, externalId: SECRET13}
`

func parse(t *testing.T, doc string) map[string]interface{} {
	t.Helper()
	var cfg map[string]interface{}
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestScrapeConfigShowsSettingsWithoutSecrets(t *testing.T) {
	cfg := parse(t, sample)
	text := renderScrapeConfig(cfg)
	for _, secret := range []string{"SECRET", "90210", "424242"} {
		if strings.Contains(text, secret) {
			t.Errorf("%s is shown:\n%s", secret, text)
		}
	}
	for _, want := range []string{
		"targetName: azure-exporter", "address: http://(hidden)@localhost:9276", "path: /metrics?token=(hidden)&module=(hidden)", "interval: 60s",
		"name: login-secret", "key: user", "passwordFile: /etc/pass", "credentialsEnv: SCRAPE_TOKEN", "type: Bearer", "insecureSkipVerify: true",
		"regex: azure_.*", "app: web", "key: tier", "- front", "- ap-northeast-2", "roleArn: (hidden)", "X-Api-Key: (hidden)", "password: (hidden)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if !strings.Contains(renderScrapeConfig(cfg), "(hidden)") || !strings.Contains(sample, "SECRET7") {
		t.Fatal("fixture")
	}
	endpoint := cfg["features"].(map[interface{}]interface{})["openAgent"].(map[interface{}]interface{})["custom"].(map[interface{}]interface{})
	if endpoint["key"] != "SECRET10" {
		t.Error("the configuration in use was changed")
	}
}

func answer(text string) Fetch {
	return func(string, time.Duration) ([]byte, error) { return []byte(text), nil }
}

func TestExporterPages(t *testing.T) {
	v := newView()
	var urls []string
	v.notePages("azure exporter", "https://192.0.2.1:9276/metrics?x=1", "/config, /status,/debug/pprof,//evil/config,/../config", func(u string, _ time.Duration) ([]byte, error) {
		v.mu.Lock()
		defer v.mu.Unlock()
		urls = append(urls, u)
		return []byte("12345"), nil
	})
	sizes := v.list()
	if len(sizes) != 2 || sizes["config-azure_exporter-192_0_2_1_9276.yaml"] != 5 || sizes["status-azure_exporter-192_0_2_1_9276.txt"] != 5 {
		t.Errorf("documents = %v", sizes)
	}
	for _, u := range urls {
		if u != "https://192.0.2.1:9276/config" && u != "https://192.0.2.1:9276/status" {
			t.Errorf("fetched %s", u)
		}
	}
	for name := range sizes {
		if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
			t.Errorf("the log page refuses the name %q", name)
		}
	}
}

func TestSlowOrBrokenExporterDoesNotHideTheOthers(t *testing.T) {
	v := newView()
	v.timeout = 50 * time.Millisecond
	v.setScrapeConfig(func() map[string]interface{} { return parse(t, sample) })
	release := make(chan struct{})
	defer close(release)
	v.notePages("slow", "http://a:1/metrics", "/status", func(string, time.Duration) ([]byte, error) { <-release; return nil, nil })
	v.notePages("broken", "http://b:1/metrics", "/status", func(string, time.Duration) ([]byte, error) { return nil, errors.New("refused") })
	v.notePages("panics", "http://c:1/metrics", "/status", func(string, time.Duration) ([]byte, error) { panic("x") })
	v.notePages("fine", "http://d:1/metrics", "/status", answer("fine"))
	started := time.Now()
	sizes := v.list()
	if d := time.Since(started); d > 2*time.Second {
		t.Errorf("took %v, the collection server gives up after 5s", d)
	}
	if len(sizes) != 5 {
		t.Errorf("documents = %v", sizes)
	}
	for name, want := range map[string]string{
		"status-slow-a_1.txt": "did not answer in time", "status-broken-b_1.txt": "refused", "status-panics-c_1.txt": "Failed", "status-fine-d_1.txt": "fine",
		scrapeConfigName: "azure-exporter",
	} {
		if page, ok := v.read(name, -1, 8000); !ok || !strings.Contains(page.Text, want) {
			t.Errorf("%s = %q %v", name, page.Text, ok)
		}
	}
}

func TestReadUsesTheListedVersionForAWhile(t *testing.T) {
	v := newView()
	clock, calls := time.Now(), 0
	v.now = func() time.Time { return clock }
	v.notePages("a", "http://a:1/metrics", "/status", func(string, time.Duration) ([]byte, error) { calls++; return []byte("x"), nil })
	v.list()
	v.read("status-a-a_1.txt", -1, 10)
	clock = clock.Add(cacheTTL)
	v.read("status-a-a_1.txt", -1, 10)
	if calls != 2 {
		t.Errorf("fetched %d times, want 2", calls)
	}
	clock = clock.Add(sourceTTL)
	if sizes := v.list(); len(sizes) != 0 {
		t.Errorf("an exporter that is gone is still listed: %v", sizes)
	}
	if _, ok := v.read("status-a-a_1.txt", -1, 10); ok {
		t.Error("an exporter that is gone can still be read")
	}
	if _, ok := v.read("OPEN-AGENT-open-20260101.log", -1, 10); ok {
		t.Error("log files are not documents")
	}
}

func TestNumberOfExportersIsLimited(t *testing.T) {
	v := newView()
	for i := 0; i < maxSources+5; i++ {
		v.notePages(strings.Repeat("a", i+1), "http://a:1/metrics", "/status", answer("x"))
	}
	if len(v.sources) != maxSources {
		t.Errorf("sources = %d", len(v.sources))
	}
}

// Walks a document the way the log page does: open, then next until the end.
func TestPagesJoinToTheWholeDocument(t *testing.T) {
	text := strings.Repeat("설정 abc\n", 500)
	for _, length := range []int64{1, 7, 100, 8000} {
		page, got, steps := cut(text, -1, length), "", 0
		for {
			got += page.Text
			if length >= 100 && !utf8.ValidString(page.Text) {
				t.Fatalf("length %d: a character is split at %d", length, page.Before)
			}
			if page.Next == -1 || steps > len(text)+1 {
				break
			}
			before := page.Before
			page = cut(text, page.Next, length)
			if page.Before != before+length {
				t.Fatalf("length %d: part starts at %d after %d", length, page.Before, before)
			}
			steps++
		}
		if got != text {
			t.Errorf("length %d: parts do not join to the document (%d and %d bytes)", length, len(got), len(text))
		}
	}
	for _, pos := range []int64{0, 5, 1 << 40} {
		cut(text, pos, 8000)
		cut("", pos, 8000)
	}
	if page := cut(text, 200, 100); page.Before != 100 {
		t.Errorf("back button starts at %d", page.Before)
	}
}
