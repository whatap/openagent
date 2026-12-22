package control

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"open-agent/pkg/k8s"
	"open-agent/pkg/scraper"
	"open-agent/pkg/webview"

	"github.com/whatap/golib/lang/pack"
	"github.com/whatap/golib/lang/value"
)

// exporter answers /metrics with the given status and names its pages.
func exporter(t *testing.T, metricsStatus int, page http.HandlerFunc) *httptest.Server {
	t.Helper()
	t.Setenv("WHATAP_HOME", t.TempDir())
	k8s.SetStandaloneMode(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			page(w, r)
			return
		}
		w.Header().Set(webview.PagesHeader, "/config,/status")
		w.WriteHeader(metricsStatus)
		w.Write([]byte("up 1\n"))
	}))
	t.Cleanup(server.Close)
	return server
}

// scrape gives every server a target name of its own, because the documents
// outlive the test.
func scrape(t *testing.T, server *httptest.Server) (target string, err error) {
	t.Helper()
	target = "t" + server.URL[strings.LastIndex(server.URL, ":")+1:]
	_, err = scraper.NewStaticEndpointsScraperTask(target, server.URL+"/metrics", "/metrics", "http", nil, nil, nil).Run()
	return target, err
}

// logPage asks for the list and for the start of every document, like the web
// console does. It returns the config and the status page of the target and the
// scrape configuration.
func logPage(t *testing.T, target string) map[string]string {
	t.Helper()
	list := pack.NewParamPack()
	processAgentLogList(list)
	files, texts := list.Get("files").(*value.MapValue), map[string]string{}
	for keys := files.Keys(); keys.HasMoreElements(); {
		name := keys.NextString()
		kind, rest, _ := strings.Cut(name, "-")
		if name == "config-scrape_config.yaml" {
			kind = "scrape_config"
		} else if !strings.HasPrefix(rest, target+"-") {
			continue
		}
		read := pack.NewParamPack()
		read.PutString("file", name)
		read.PutLong("pos", -1)
		read.PutLong("length", 8000)
		processAgentLogRead(read)
		texts[kind] = read.GetString("text")
		if files.GetLong(name) != int64(len(texts[kind])) || read.GetLong("next") != -1 {
			t.Errorf("%s: size %d, text %q, next %d", name, files.GetLong(name), texts[kind], read.GetLong("next"))
		}
	}
	return texts
}

// documents waits until both pages of the exporter are there.
func documents(t *testing.T, target string) map[string]string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		texts := logPage(t, target)
		if texts["config"] != "" && texts["status"] != "" {
			return texts
		}
		if time.Now().After(deadline) {
			t.Fatalf("documents = %v", texts)
		}
	}
}

// The way of a request from the web console: the exporter names its pages in
// the scrape response, the log list has them, and reading one returns its text.
func TestLogPageShowsConfigurationAndExporterStatus(t *testing.T) {
	server := exporter(t, 200, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, map[string]string{"/status": "configured metrics: 100, ok 90", "/config": "client_secret: (set)"}[r.URL.Path])
	})
	webview.SetScrapeConfig(func() map[string]interface{} {
		return map[string]interface{}{"features": map[interface{}]interface{}{"password": "SECRET"}}
	})
	target, err := scrape(t, server)
	if err != nil {
		t.Fatal(err)
	}
	found := documents(t, target)
	if !strings.HasSuffix(found["status"], "\nconfigured metrics: 100, ok 90") || !strings.HasSuffix(found["config"], "\nclient_secret: (set)") {
		t.Errorf("exporter documents = %v", found)
	}
	if text := found["scrape_config"]; !strings.Contains(text, "password: (hidden)") || strings.Contains(text, "SECRET") {
		t.Errorf("scrape configuration = %q", text)
	}
}

func TestFailingExporterTellsWhy(t *testing.T) {
	server := exporter(t, 500, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "last collection failed: invalid client secret")
	})
	target, err := scrape(t, server)
	if err == nil {
		t.Fatal("the scrape did not fail")
	}
	if text := documents(t, target)["status"]; !strings.HasSuffix(text, "\nlast collection failed: invalid client secret") {
		t.Errorf("status = %q", text)
	}
}

func TestLongPageIsCut(t *testing.T) {
	server := exporter(t, 200, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, strings.Repeat("0123456\n", 1<<17)) })
	target, err := scrape(t, server)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for name, size := range webview.List() {
			if strings.HasPrefix(name, "status-"+target+"-") {
				if page, _ := webview.Read(name, size, 100); size > webview.MaxPage+200 || !strings.HasSuffix(page.Text, "(cut)") {
					t.Errorf("size %d, end of the text %q", size, page.Text)
				}
				return
			}
		}
	}
	t.Fatal("no document")
}

// A redirect could show a server that only the agent reaches.
func TestPagesDoNotLeadToOtherServers(t *testing.T) {
	var asked atomic.Bool
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(true)
		fmt.Fprint(w, "INTERNAL")
	}))
	defer internal.Close()
	server := exporter(t, 200, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, internal.URL, http.StatusFound) })
	target, err := scrape(t, server)
	if err != nil {
		t.Fatal(err)
	}
	if text := documents(t, target)["status"]; !strings.Contains(text, "302") || strings.Contains(text, "INTERNAL") || asked.Load() {
		t.Errorf("status = %q, other server asked = %v", text, asked.Load())
	}
}

// The collection server waits 5 seconds for each answer, and the agent handles
// one command after the other.
func TestHangingExporterDoesNotDelayTheLogPage(t *testing.T) {
	release := make(chan struct{})
	server := exporter(t, 200, func(w http.ResponseWriter, r *http.Request) { <-release })
	defer close(release)
	started := time.Now()
	target, err := scrape(t, server)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		logPage(t, target)
	}
	if d := time.Since(started); d > time.Second {
		t.Errorf("a scrape and 20 visits of the page took %v", d)
	}
}

func TestDocumentsCanBeTurnedOff(t *testing.T) {
	var asked atomic.Bool
	server := exporter(t, 200, func(w http.ResponseWriter, r *http.Request) { asked.Store(true) })
	webview.SetScrapeConfig(func() map[string]interface{} { return nil })
	t.Setenv("web_config_view_enabled", "false")
	if _, err := scrape(t, server); err != nil {
		t.Fatal(err)
	}
	if docs := webview.List(); len(docs) != 0 {
		t.Errorf("documents = %v", docs)
	}
	if _, ok := webview.Read("config-scrape_config.yaml", -1, 100); ok {
		t.Error("document can be read although it is turned off")
	}
	time.Sleep(50 * time.Millisecond)
	if asked.Load() {
		t.Error("pages are read although they are turned off")
	}
}
