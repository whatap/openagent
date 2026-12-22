package webview

import (
	"errors"
	"fmt"
	"html"
	"strings"
	"sync"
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
      - address: "user:SECRET14@SECRET15@192.0.2.1:9276"
        path: /metrics;SECRET16
        authorization: {type: Bearer SECRET17, credentialsEnv: eyJ.SECRET18}
        labels: {team: infra, type: a b, nested: {password: SECRET19}}
      - address: "192.0.2.2:9276?SECRET20&a=SECRET21#SECRET22"
        path: /metrics?SECRET25==
        authorization: {type: Bearer, credentials:SECRET23}
        basicAuth: {aSECRET24thatIsMuchLongerThanTheNameOfASetting}
        tlsConfig: {eyJ.SECRET28}
        params: {"match[]": [SECRET26], "SECRET27=": x}
        labels: {app.kubernetes.io/part-of: monitoring}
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
		"address: (hidden)@192.0.2.1:9276", "path: /metrics;(hidden)", "address: 192.0.2.2:9276?(hidden)&a=(hidden)&(hidden)", "team: infra", "type: a b",
		"path: /metrics?(hidden)", "match[]:", "app.kubernetes.io/part-of: monitoring", "(hidden): null",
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

// scrape registers the pages like a scrape does and waits until they are read.
func (v *View) scrape(t *testing.T, target, url, header string, fetch Fetch) {
	t.Helper()
	v.refresh(target, url, header, fetch)
	v.settle(t)
}

func (v *View) settle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		v.mu.Lock()
		reading := 0
		for _, d := range v.pages {
			if d.reading {
				reading++
			}
		}
		v.mu.Unlock()
		if reading == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d pages are still being read", reading)
		}
	}
}

func (v *View) text(t *testing.T, name string) string {
	t.Helper()
	page, ok := v.open(name, -1, 8000)
	if !ok {
		t.Fatalf("no document %s in %v", name, v.list())
	}
	return html.UnescapeString(page.Text)
}

func answer(text string) Fetch {
	return func(string) ([]byte, error) { return []byte(text), nil }
}

func TestExporterPages(t *testing.T) {
	v := newView()
	v.now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	var mu sync.Mutex
	urls := map[string]bool{}
	v.scrape(t, "azure exporter", "https://192.0.2.1:9276/metrics", "/config, /status,/debug/pprof,//evil/config,/../config", func(u string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		urls[u] = true
		return []byte("12345"), nil
	})
	if len(urls) != 2 || !urls["https://192.0.2.1:9276/config"] || !urls["https://192.0.2.1:9276/status"] {
		t.Errorf("read %v", urls)
	}
	sizes, want := v.list(), "# https://192.0.2.1:9276/status at 2026-01-02T03:04:05Z\n12345"
	if len(sizes) != 2 || sizes["config-azure_exporter-192_0_2_1_9276.yaml"] != int64(len(want)) || sizes["status-azure_exporter-192_0_2_1_9276.txt"] != int64(len(want)) {
		t.Errorf("documents = %v", sizes)
	}
	if text := v.text(t, "status-azure_exporter-192_0_2_1_9276.txt"); text != want {
		t.Errorf("text = %q", text)
	}
	for name := range sizes {
		if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
			t.Errorf("the log page refuses the name %q", name)
		}
	}
}

// Behind a proxy another path can be another server. Credentials in the URL are
// needed for the request, but not shown.
func TestPageIsNextToTheMetrics(t *testing.T) {
	for metrics, want := range map[string]string{
		"http://h:1/azure-metrics": "", "http://h:1/team%2Fa/metrics": "", "http://h:1/app;id=PW/metrics": "http://h:1/app;id=PW/status",
		"http://h:1": "http://h:1/status", "http://h:1/metrics/": "http://h:1/status", "http://h:1/a/b/metrics": "http://h:1/a/b/status",
		"http://user:PW@h:1/metrics?token=PW": "http://user:PW@h:1/status?token=PW",
	} {
		v, got := newView(), ""
		v.scrape(t, "a", metrics, "/status", func(u string) ([]byte, error) { got = u; return nil, errors.New("refused") })
		if got != want {
			t.Errorf("%s: read %s, want %s", metrics, got, want)
		}
		if want == "" {
			continue
		}
		if text := v.text(t, "status-a-h_1.txt"); strings.Contains(text, "PW") || !strings.Contains(text, "refused") {
			t.Errorf("%s: text = %q", metrics, text)
		}
	}
}

// The collection server gives up after 5 seconds, and a hanging exporter must
// not pile up requests.
func TestNobodyWaitsForAnExporter(t *testing.T) {
	v := newView()
	clock := time.Now()
	v.now = func() time.Time { return clock }
	v.setScrapeConfig(func() map[string]interface{} { return parse(t, sample) })
	release, calls := make(chan struct{}), 0
	hanging := func(string) ([]byte, error) { calls++; <-release; return []byte("late"), nil }
	v.refresh("slow", "http://a:1/metrics", "/status", hanging)
	v.refresh("broken", "http://b:1/metrics", "/status", func(string) ([]byte, error) { return nil, errors.New("refused") })
	v.refresh("panics", "http://c:1/metrics", "/status", func(string) ([]byte, error) { panic("x") })
	v.refresh("fine", "http://d:1/metrics", "/status", answer("fine"))
	for i := 0; i < 10; i++ {
		clock = clock.Add(readInterval)
		v.refresh("slow", "http://a:1/metrics", "/status", hanging)
	}
	started := time.Now()
	for len(v.list()) != 4 && time.Since(started) < 3*time.Second {
		time.Sleep(time.Millisecond)
	}
	for name, want := range map[string]string{
		"status-broken-b_1.txt": "Failed to read this page: refused", "status-panics-c_1.txt": "Failed to read this page", "status-fine-d_1.txt": "fine",
		scrapeConfigName: "azure-exporter",
	} {
		if text := v.text(t, name); !strings.Contains(text, want) {
			t.Errorf("%s = %q", name, text)
		}
	}
	if d := time.Since(started); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	close(release)
	v.settle(t)
	if text := v.text(t, "status-slow-a_1.txt"); calls != 1 || !strings.HasSuffix(text, "\nlate") {
		t.Errorf("%d requests at the same time, text = %q", calls, text)
	}
}

// Only a scrape leads to requests. The address of an exporter that is gone can
// belong to somebody else, who must not get the credentials.
func TestExporterThatIsGoneGetsNoRequests(t *testing.T) {
	v := newView()
	clock, calls := time.Now(), 0
	v.now = func() time.Time { return clock }
	count := func(string) ([]byte, error) { calls++; return []byte(fmt.Sprint("read ", calls)), nil }
	for i, want := range []int{1, 1, 1, 2, 2, 2, 3} { // a scrape every 10 seconds
		v.scrape(t, "a", "http://a:1/metrics", "/status", count)
		if calls != want {
			t.Errorf("scrape %d: %d requests, want %d", i, calls, want)
		}
		clock = clock.Add(readInterval / 3)
	}
	clock = clock.Add(keepFor - readInterval)
	if text := v.text(t, "status-a-a_1.txt"); len(v.list()) != 1 || !strings.HasSuffix(text, "read 3") || calls != 3 {
		t.Errorf("after an hour without a scrape: %q, %d requests", text, calls)
	}
	clock = clock.Add(readInterval)
	if sizes := v.list(); len(sizes) != 0 {
		t.Errorf("an exporter that is gone is still listed: %v", sizes)
	}
	for _, name := range []string{"status-a-a_1.txt", "OPEN-AGENT-open-20260101.log", scrapeConfigName} {
		if _, ok := v.open(name, -1, 10); ok {
			t.Errorf("%s is not a document", name)
		}
	}
}

func TestNumberOfPagesIsLimited(t *testing.T) {
	v := newView()
	clock := time.Now()
	v.now = func() time.Time { return clock }
	for i := 0; i < maxPages+5; i++ {
		v.scrape(t, fmt.Sprint("t", i), "http://a:1/metrics", "/status", answer("x"))
	}
	if len(v.pages) != maxPages {
		t.Errorf("pages = %d", len(v.pages))
	}
	clock = clock.Add(keepFor + time.Second)
	v.scrape(t, "new", "http://a:1/metrics", "/status", answer("x"))
	if sizes := v.list(); len(sizes) != 1 {
		t.Errorf("documents = %v", sizes)
	}
	v.scrape(t, "big", "http://a:1/metrics", "/status", answer(strings.Repeat("x", MaxPage+1)))
	if size := v.list()["status-big-a_1.txt"]; size > MaxPage+100 || !strings.HasSuffix(v.pages["big http://a:1/status"].text, "x\n(cut)") {
		t.Errorf("size of a large page = %d", size)
	}
	v.scrape(t, "full", "http://a:1/metrics", "/status", answer(strings.Repeat("x", MaxPage)))
	if strings.Contains(v.pages["full http://a:1/status"].text, "(cut)") {
		t.Error("a page of the largest size is cut")
	}
}

func TestEveryPageHasItsOwnName(t *testing.T) {
	v := newView()
	for _, target := range [][2]string{{"a", "[fe80::1]:1"}, {"a", "[fe80:1::]:1"}, {"a-b", "c:1"}, {"a", "b-c:1"}, {"애저", "h:1"}, {"구글", "h:1"}} {
		v.scrape(t, target[0], "http://"+target[1]+"/metrics", "/status", answer(target[0]+target[1]))
	}
	texts := map[string]bool{}
	for name := range v.list() {
		texts[v.text(t, name)] = true
	}
	if len(texts) != 6 {
		t.Errorf("%d of 6 documents can be read: %v", len(texts), v.list())
	}
}

// Somebody who goes to the next part gets the part of the text he opened.
func TestOpenedDocumentDoesNotChange(t *testing.T) {
	v := newView()
	clock, version := time.Now(), "old"
	v.now = func() time.Time { return clock }
	fetch := func(string) ([]byte, error) { return []byte(strings.Repeat(version+"\n", 5000)), nil }
	v.setScrapeConfig(func() map[string]interface{} {
		return map[string]interface{}{"matchLabels": map[string]interface{}{"a": strings.Repeat(version+" ", 5000)}}
	})
	v.scrape(t, "a", "http://a:1/metrics", "/status", fetch)
	for _, name := range []string{"status-a-a_1.txt", scrapeConfigName} {
		version = "old"
		clock = clock.Add(readInterval)
		v.scrape(t, "a", "http://a:1/metrics", "/status", fetch)
		first, _ := v.open(name, -1, 8000)
		version = "new"
		clock = clock.Add(readInterval)
		v.scrape(t, "a", "http://a:1/metrics", "/status", fetch)
		if next, _ := v.open(name, first.Next, 8000); !strings.Contains(next.Text, "old") || strings.Contains(next.Text, "new") {
			t.Errorf("%s: the next part is from another version", name)
		}
		for _, pos := range []int64{0, -1} {
			if again, _ := v.open(name, pos, 8000); strings.Contains(again.Text, "old") || !strings.Contains(again.Text, "new") {
				t.Errorf("%s: opened at %d, but not the current version", name, pos)
			}
		}
	}
}

// The log page shows what it gets as HTML.
func TestTextIsNotHTML(t *testing.T) {
	v := newView()
	v.scrape(t, "a", "http://a:1/metrics", "/status", answer("<form action=//evil>\x1b[31m&amp;\r\n\tx\x00\xff"))
	page, _ := v.open("status-a-a_1.txt", -1, 8000)
	if !strings.HasSuffix(page.Text, "\n&lt;form action=//evil&gt;[31m&amp;amp;\n\tx\uFFFD") {
		t.Errorf("text = %q", page.Text)
	}
	if text := cut("  a: 1\n  b: 2\n", -1, 8000).Text; text != "&#32; a: 1\n  b: 2\n" {
		t.Errorf("the first line loses its indentation: %q", text)
	}
}

// Walks a document the way the log page does: open, then next until the end.
func TestPartsJoinToTheWholeDocument(t *testing.T) {
	lines, longLine := strings.Repeat("  설정 <abc>\n", 1500), strings.Repeat("가나다 abc", 3000)
	for _, text := range []string{lines, longLine, longLine + "\n" + lines, "x", "\n"} {
		for _, length := range []int64{1, 7, 100, 8000} {
			part, got, steps := cut(text, -1, length), "", 0
			for {
				plain := html.UnescapeString(part.Text)
				if !utf8.ValidString(plain) {
					t.Fatalf("length %d: a character is split at %d", length, part.Before)
				}
				if text == lines && got != "" && plain != "" && !strings.HasSuffix(got, "\n") {
					t.Fatalf("length %d: the part at %d starts within a line", length, part.Before)
				}
				got += plain
				if part.Next == -1 || steps > len(text)+1 {
					break
				}
				before := part.Before
				part = cut(text, part.Next, length)
				if part.Before != before+length {
					t.Fatalf("length %d: part starts at %d after %d", length, part.Before, before)
				}
				steps++
			}
			if got != text {
				t.Errorf("length %d: parts do not join to the document (%d and %d bytes)", length, len(got), len(text))
			}
		}
	}
	for _, pos := range []int64{0, 5, 1 << 40} {
		cut(lines, pos, 8000)
		cut("", pos, 8000)
	}
	if page := cut(lines, 200, 100); page.Before != 100 {
		t.Errorf("back button starts at %d", page.Before)
	}
}
