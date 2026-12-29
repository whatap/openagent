package client

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGetPage(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/target", http.StatusFound)
		case "/error":
			w.Header().Set("X-Test", "value")
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusInternalServerError)
		default:
			fmt.Fprint(w, strings.Repeat("x", 100))
		}
	}))
	defer srv.Close()
	c := &HTTPClient{client: &http.Client{Timeout: time.Second}}

	for _, tls := range []*TLSConfig{nil, {InsecureSkipVerify: true}} {
		if body, err := c.GetPage(srv.URL+"/long", 7, tls, nil, nil); err != nil || string(body) != "xxxxxxx" {
			t.Errorf("limited page = %q, %v", body, err)
		}
		asked = nil
		if body, err := c.GetPage(srv.URL+"/redirect", 7, tls, nil, nil); err == nil || !strings.Contains(err.Error(), "302") || body != nil {
			t.Errorf("redirect = %q, %v", body, err)
		}
		if len(asked) != 1 {
			t.Errorf("asked for %v", asked)
		}
	}
	// Scrapes are neither limited nor kept from following a redirect.
	if body, _, err := c.ExecuteGetWithAuthResponse(srv.URL+"/redirect", nil, nil, nil, 0); err != nil || len(body) != 100 {
		t.Errorf("scrape = %d bytes, %v", len(body), err)
	}
	if body, header, err := c.ExecuteGetWithAuthHeader(srv.URL+"/error", nil, nil, nil, 0); err == nil || body != nil || header.Get("X-Test") != "value" {
		t.Errorf("HTTP error = %q, %v, %v", body, header, err)
	}
	if body, contentType, err := c.ExecuteGetWithAuthResponse(srv.URL+"/error", nil, nil, nil, 0); err == nil || body != nil || contentType != "" {
		t.Errorf("HTTP error = %q, %q, %v", body, contentType, err)
	}
}

func TestGetPageErrorHasNoCredentials(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	address := srv.Listener.Addr().String()
	srv.Close()
	c := &HTTPClient{client: &http.Client{Timeout: time.Second}}
	if _, err := c.GetPage("http://name:word@"+address+"/status?token=word", 7, nil, nil, nil); err == nil || strings.Contains(err.Error(), "word") || strings.Contains(err.Error(), "name") {
		t.Errorf("error = %v", err)
	}
}
