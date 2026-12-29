// Package webview offers read-only documents on the agent log page of the web
// console: the scrape configuration without secrets, and the pages exporters
// publish about themselves. An operator can check what is collected without
// logging in to the server.
//
// The console is answered from memory: the collection server gives up after 5
// seconds, and the agent handles one command at a time. The pages of an exporter
// are read right after it answered a scrape, and only then. A target that is
// gone gets no more requests, and none of the credentials that go with them.
package webview

import (
	"fmt"
	"html"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"open-agent/pkg/config"
)

// PagesHeader is the response header with which an exporter names the pages
// that describe it, separated by commas. Only the pages in pageNames are used.
const PagesHeader = "X-Whatap-Exporter-Pages"

// MaxPage is the size up to which a page is shown.
const MaxPage = 256 * 1024

const (
	scrapeConfigName = "config-scrape_config.yaml"
	enabledKey       = "web_config_view_enabled"

	// A page is not read again before this has passed.
	readInterval = 30 * time.Second
	// The pages of an exporter that did not answer for this long are dropped.
	keepFor  = time.Hour
	maxPages = 50
)

// pageNames maps the pages of an exporter to the format of the document name.
var pageNames = map[string]string{
	"/config": "config-%s.yaml",
	"/status": "status-%s.txt",
}

// Fetch reads a page with the credentials and TLS settings of the scrape
// target it belongs to. It returns more than MaxPage bytes when there is more.
type Fetch func(pageURL string) ([]byte, error)

// document is an entry of the log page.
type document struct {
	name string
	text string
	// opened is the version somebody pages through. It stays the same until the
	// document is opened again.
	opened string

	answered time.Time // when the exporter last answered a scrape
	read     time.Time // when text was last asked for
	reading  bool
}

// Page is one part of a document, in the form the log page asks for.
type Page struct {
	Before int64
	Next   int64
	Text   string // HTML
}

// View holds the documents of one agent.
type View struct {
	mu           sync.Mutex
	scrapeConfig func() map[string]interface{}
	config       document
	pages        map[string]*document // by target and URL
	now          func() time.Time
}

func newView() *View {
	return &View{config: document{name: scrapeConfigName}, pages: map[string]*document{}, now: time.Now}
}

var instance = newView()

func enabled() bool { return config.GetBoolWithDefault(enabledKey, true) }

// SetScrapeConfig registers where the scrape configuration in use is read from.
func SetScrapeConfig(source func() map[string]interface{}) { instance.setScrapeConfig(source) }

// Refresh reads the pages an exporter named in its answer to a scrape. It does
// not wait for them.
func Refresh(targetName, targetURL, header string, fetch Fetch) {
	if enabled() {
		instance.refresh(targetName, targetURL, header, fetch)
	}
}

// List returns the size of every document by name.
func List() map[string]int64 {
	if !enabled() {
		return nil
	}
	return instance.list()
}

// Read returns the part of a document that ends at pos. ok is false when there
// is no such document.
func Read(name string, pos, length int64) (page Page, ok bool) {
	if !enabled() {
		return Page{}, false
	}
	return instance.open(name, pos, length)
}

func (v *View) setScrapeConfig(source func() map[string]interface{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.scrapeConfig = source
}

func (v *View) refresh(targetName, targetURL, header string, fetch Fetch) {
	target, err := url.Parse(targetURL)
	if err != nil || target.Host == "" || target.RawPath != "" {
		return
	}
	// The pages are next to the metrics. Behind a gateway, another path can lead
	// to another server.
	dir, last := path.Split(strings.TrimSuffix(target.Path, "/"))
	if last != "" && last != "metrics" {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.forget()
	for _, page := range strings.Split(header, ",") {
		page = strings.TrimSpace(page)
		format, ok := pageNames[page]
		if !ok {
			continue
		}
		u := *target
		u.Path, u.Fragment = path.Join("/", dir, page), ""
		d := v.page(targetName, &u, format)
		if d == nil {
			continue
		}
		d.answered = v.now()
		if !d.reading && d.answered.Sub(d.read) >= readInterval {
			d.reading, d.read = true, d.answered
			go v.readPage(d, u, d.read, fetch)
		}
	}
}

// forget drops the pages of exporters that are gone.
func (v *View) forget() {
	for key, d := range v.pages {
		if v.now().Sub(d.answered) > keepFor {
			delete(v.pages, key)
		}
	}
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// page returns the document of a page, or nil when there are too many.
func (v *View) page(targetName string, u *url.URL, format string) *document {
	key := targetName + " " + u.Scheme + "://" + u.Host + u.Path
	if d := v.pages[key]; d != nil {
		return d
	}
	if len(v.pages) >= maxPages {
		return nil
	}
	label := unsafeName.ReplaceAllString(targetName+"-"+u.Host, "_")
	name := fmt.Sprintf(format, label)
	for i := 2; v.find(name) != nil; i++ {
		name = fmt.Sprintf(format, label+"_"+strconv.Itoa(i))
	}
	d := &document{name: name}
	v.pages[key] = d
	return d
}

func (v *View) find(name string) *document {
	if name == scrapeConfigName {
		if v.scrapeConfig == nil {
			return nil
		}
		return &v.config
	}
	for _, d := range v.pages {
		if d.name == name {
			return d
		}
	}
	return nil
}

// address is a URL without anything that could be a credential.
func address(u *url.URL) string {
	return hideQuery((&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String())
}

func (v *View) readPage(d *document, u url.URL, at time.Time, fetch Fetch) {
	text := "Failed to read this page"
	defer func() {
		recover()
		v.mu.Lock()
		defer v.mu.Unlock()
		d.text, d.reading = printable(fmt.Sprintf("# %s at %s\n%s", address(&u), at.Format(time.RFC3339), text)), false
	}()
	body, err := fetch(u.String())
	switch {
	case err != nil:
		text = fmt.Sprintf("Failed to read this page: %v", err)
	case len(body) > MaxPage:
		text = string(body[:MaxPage]) + "\n(cut)"
	default:
		text = string(body)
	}
}

// printable removes control characters. The server turns ANSI codes into HTML.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, text)
}

func (v *View) list() map[string]int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.forget()
	sizes := map[string]int64{}
	if v.scrapeConfig != nil {
		sizes[scrapeConfigName] = int64(len(renderScrapeConfig(v.scrapeConfig())))
	}
	for _, d := range v.pages {
		if d.text != "" { // read at least once
			sizes[d.name] = int64(len(d.text))
		}
	}
	return sizes
}

func (v *View) open(name string, pos, length int64) (Page, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	d := v.find(name)
	if d == nil {
		return Page{}, false
	}
	if pos <= 0 || d.opened == "" {
		if d == &v.config {
			d.text = renderScrapeConfig(v.scrapeConfig())
		}
		d.opened = d.text
	}
	return cut(d.opened, pos, length), true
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
	page.Text = escape(text[lineStart(text, int(start)):lineStart(text, int(end))])
	return page
}

// lineStart moves an offset back to the start of the line it points into, so
// that neighbouring parts neither lose nor repeat anything. When the line is
// very long, it moves to the start of a character.
func lineStart(text string, i int) int {
	if i >= len(text) {
		return len(text)
	}
	from := max(0, i-1000)
	if n := strings.LastIndexByte(text[from:i], '\n'); n >= 0 || from == 0 {
		return from + n + 1
	}
	for i > 0 && !utf8.RuneStart(text[i]) {
		i--
	}
	return i
}

// escape turns text into HTML, because the log page shows it as such. The server
// removes white space at both ends, which would move the first line.
func escape(text string) string {
	text = html.EscapeString(text)
	if strings.HasPrefix(text, " ") {
		text = "&#32;" + text[1:]
	}
	return text
}
