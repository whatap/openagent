package control

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"open-agent/pkg/k8s"
	"open-agent/pkg/scraper"
	"open-agent/pkg/webview"

	"github.com/whatap/golib/lang/pack"
	"github.com/whatap/golib/lang/value"
)

// The way of a request from the web console: the exporter names its pages in
// the scrape response, the log list has them, and reading one returns its text.
func TestLogPageShowsConfigurationAndExporterStatus(t *testing.T) {
	t.Setenv("WHATAP_HOME", t.TempDir())
	k8s.SetStandaloneMode(true)
	exporter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			w.Header().Set(webview.PagesHeader, "/config,/status")
			w.Write([]byte("up 1\n"))
		case "/status":
			w.Write([]byte("configured metrics: 100, ok 90"))
		case "/config":
			w.Write([]byte("client_secret: (set)"))
		}
	}))
	defer exporter.Close()
	webview.SetScrapeConfig(func() map[string]interface{} {
		return map[string]interface{}{"features": map[interface{}]interface{}{"password": "SECRET"}}
	})
	task := scraper.NewStaticEndpointsScraperTask("azure", exporter.URL+"/metrics", "/metrics", "http", nil, nil, nil)
	if raw, err := task.Run(); err != nil || raw.RawData != "up 1\n" {
		t.Fatalf("scrape: %v %v", raw, err)
	}

	list := pack.NewParamPack()
	processAgentLogList(list)
	files := list.Get("files").(*value.MapValue)
	found := map[string]string{}
	for keys := files.Keys(); keys.HasMoreElements(); {
		name := keys.NextString()
		read := pack.NewParamPack()
		read.PutString("file", name)
		read.PutLong("pos", -1)
		read.PutLong("length", 8000)
		processAgentLogRead(read)
		found[strings.SplitN(name, "-", 3)[0]+"-"+strings.SplitN(name, "-", 3)[1]] = read.GetString("text")
		if files.GetLong(name) != int64(len(read.GetString("text"))) || read.GetLong("next") != -1 {
			t.Errorf("%s: size %d, text %q, next %d", name, files.GetLong(name), read.GetString("text"), read.GetLong("next"))
		}
	}
	if found["status-azure"] != "configured metrics: 100, ok 90" || found["config-azure"] != "client_secret: (set)" {
		t.Errorf("exporter documents = %v", found)
	}
	if text := found["config-scrape_config.yaml"]; !strings.Contains(text, "password: (hidden)") || strings.Contains(text, "SECRET") {
		t.Errorf("scrape configuration = %q", text)
	}
}

func TestDocumentsCanBeTurnedOff(t *testing.T) {
	webview.SetScrapeConfig(func() map[string]interface{} { return nil })
	t.Setenv("web_config_view_enabled", "false")
	if docs := webview.List(); len(docs) != 0 {
		t.Errorf("documents = %v", docs)
	}
	if _, ok := webview.Read("config-scrape_config.yaml", -1, 100); ok {
		t.Error("document can be read although it is turned off")
	}
}
