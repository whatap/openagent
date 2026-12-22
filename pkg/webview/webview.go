// Package webview offers read-only documents on the agent log page of the web
// console: the scrape configuration without secrets, and the pages exporters
// publish about themselves. An operator can check what is collected without
// logging in to the server.
package webview

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"open-agent/pkg/config"
)

// PagesHeader is the response header with which an exporter names the pages
// that describe it, separated by commas. Only the pages in pageNames are used.
const PagesHeader = "X-Whatap-Exporter-Pages"

const (
	scrapeConfigName = "config-scrape_config.yaml"
	enabledKey       = "web_config_view_enabled"

	// The collection server waits 5 seconds for an answer of the agent.
	fetchTimeout = 3 * time.Second
	// Pages are read again when the document shown is older than this.
	cacheTTL = time.Minute
	// An exporter that was not scraped for this long is no longer listed.
	sourceTTL   = 24 * time.Hour
	maxSources  = 50
	maxDocument = 1024 * 1024
)

// pageNames maps the pages of an exporter to the format of the document name.
var pageNames = map[string]string{
	"/config": "config-%s.yaml",
	"/status": "status-%s.txt",
}

// Fetch reads a page with the credentials and TLS settings of the scrape
// target it belongs to.
type Fetch func(pageURL string, timeout time.Duration) ([]byte, error)

type source struct {
	url   string
	fetch Fetch
	seen  time.Time
}

type document struct {
	text string
	at   time.Time
}

// Page is one part of a document, in the form the log page asks for.
type Page struct {
	Before int64
	Next   int64
	Text   string
}

// View holds the documents of one agent.
type View struct {
	mu           sync.Mutex
	scrapeConfig func() map[string]interface{}
	sources      map[string]source // by document name
	documents    map[string]document
	now          func() time.Time
	timeout      time.Duration
}

func newView() *View {
	return &View{sources: map[string]source{}, documents: map[string]document{}, now: time.Now, timeout: fetchTimeout}
}

var instance = newView()

// SetScrapeConfig registers where the scrape configuration in use is read from.
func SetScrapeConfig(source func() map[string]interface{}) { instance.setScrapeConfig(source) }

// NotePages registers the pages an exporter named in its scrape response.
func NotePages(targetName, targetURL, header string, fetch Fetch) {
	instance.notePages(targetName, targetURL, header, fetch)
}

// List returns the size of every document by name.
func List() map[string]int64 {
	if !config.GetBoolWithDefault(enabledKey, true) {
		return nil
	}
	return instance.list()
}

// Read returns the part of a document that ends at pos. ok is false when there
// is no such document.
func Read(name string, pos, length int64) (page Page, ok bool) {
	if !config.GetBoolWithDefault(enabledKey, true) {
		return Page{}, false
	}
	return instance.read(name, pos, length)
}

func (v *View) setScrapeConfig(source func() map[string]interface{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.scrapeConfig = source
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func (v *View) notePages(targetName, targetURL, header string, fetch Fetch) {
	target, err := url.Parse(targetURL)
	if err != nil || target.Host == "" {
		return
	}
	label := unsafeName.ReplaceAllString(targetName+"-"+target.Host, "_")

	v.mu.Lock()
	defer v.mu.Unlock()
	for _, page := range strings.Split(header, ",") {
		format, ok := pageNames[strings.TrimSpace(page)]
		if !ok {
			continue
		}
		name := fmt.Sprintf(format, label)
		if _, known := v.sources[name]; !known && len(v.sources) >= maxSources {
			continue
		}
		// Same server as the scrape target, only the path differs.
		u := url.URL{Scheme: target.Scheme, Host: target.Host, Path: strings.TrimSpace(page)}
		v.sources[name] = source{url: u.String(), fetch: fetch, seen: v.now()}
	}
}

func (v *View) list() map[string]int64 {
	v.mu.Lock()
	hasConfig := v.scrapeConfig != nil
	names := make([]string, 0, len(v.sources))
	for name, s := range v.sources {
		if v.now().Sub(s.seen) > sourceTTL {
			delete(v.sources, name)
			delete(v.documents, name)
			continue
		}
		names = append(names, name)
	}
	v.mu.Unlock()
	if hasConfig {
		names = append(names, scrapeConfigName)
	}
	sort.Strings(names)

	sizes := map[string]int64{}
	for name, text := range v.load(names) {
		sizes[name] = int64(len(text))
	}
	return sizes
}

// load reads the documents at the same time, because the answer has to be back
// before the collection server gives up.
func (v *View) load(names []string) map[string]string {
	type result struct{ name, text string }
	results := make(chan result, len(names))
	for _, name := range names {
		go func(name string) {
			defer func() {
				if r := recover(); r != nil {
					results <- result{name, "Failed to read this document"}
				}
			}()
			results <- result{name, v.render(name)}
		}(name)
	}

	texts := map[string]string{}
	deadline := time.After(v.timeout + 500*time.Millisecond)
	for range names {
		select {
		case r := <-results:
			texts[r.name] = r.text
		case <-deadline:
			for _, name := range names {
				if _, ok := texts[name]; !ok {
					texts[name] = "The exporter did not answer in time"
				}
			}
		}
		if len(texts) == len(names) {
			break
		}
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	for name, text := range texts {
		v.documents[name] = document{text: text, at: v.now()}
	}
	return texts
}

func (v *View) render(name string) string {
	v.mu.Lock()
	scrapeConfig, s := v.scrapeConfig, v.sources[name]
	v.mu.Unlock()

	if name == scrapeConfigName {
		return renderScrapeConfig(scrapeConfig())
	}
	body, err := s.fetch(s.url, v.timeout)
	if err != nil {
		return fmt.Sprintf("Failed to read %s: %v", s.url, err)
	}
	if len(body) > maxDocument {
		body = append(body[:runeStart(body, maxDocument)], "\n(cut)"...)
	}
	return string(body)
}

func (v *View) read(name string, pos, length int64) (Page, bool) {
	v.mu.Lock()
	_, known := v.sources[name]
	known = known || (name == scrapeConfigName && v.scrapeConfig != nil)
	doc, cached := v.documents[name]
	fresh := cached && v.now().Sub(doc.at) < cacheTTL
	v.mu.Unlock()
	if !known {
		return Page{}, false
	}
	if !fresh {
		doc.text = v.load([]string{name})[name]
	}
	return cut(doc.text, pos, length), true
}

// cut returns the part of the text that ends at pos, like the log files do. A
// negative pos means the end of a log file. A document is read from the top, so
// here it returns the first part.
func cut(text string, pos, length int64) Page {
	size := int64(len(text))
	if length <= 0 {
		length = 8000
	}
	if pos < 0 {
		pos = length
	}
	if pos > size+length {
		pos = size + length
	}
	start := pos - length
	if start < 0 {
		start = 0
	}
	end := start + length
	page := Page{Before: start, Next: end + length}
	if end >= size {
		end, page.Next = size, -1
	}
	if start > size {
		start = size
	}
	body := []byte(text)
	page.Text = string(body[runeStart(body, int(start)):runeStart(body, int(end))])
	return page
}

// runeStart moves an index back to the start of the character it points into,
// so that neighbouring parts neither lose nor repeat a character.
func runeStart(b []byte, i int) int {
	for i > 0 && i < len(b) && !utf8.RuneStart(b[i]) {
		i--
	}
	return i
}
