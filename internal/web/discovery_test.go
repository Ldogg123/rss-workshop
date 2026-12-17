package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"rss-workshop/internal/extract"
)

func TestDiscoverDemoFeedWithoutFollowingOrSaving(t *testing.T) {
	h := newPortabilityHarness(t)
	page, err := os.ReadFile("../../docs/examples/demo-site/index.html")
	if err != nil {
		t.Fatal(err)
	}
	h.fetcher.body = page
	w := h.request("POST", "/api/discover", []byte(`{"url":"https://example.com/demo/index.html"}`))
	var out struct {
		Feeds []extract.FeedLink `json:"feeds"`
	}
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Feeds) != 1 || out.Feeds[0].URL != "https://example.com/demo/feed.xml" || out.Feeds[0].Format != "RSS" {
		t.Fatalf("discovery = %d %s", w.Code, w.Body.String())
	}
	if saved, err := h.app.Store.List(t.Context()); err != nil || len(saved) != 0 || h.fetcher.calls.Load() != 1 {
		t.Fatalf("saved %d feeds, requests %d, error %v", len(saved), h.fetcher.calls.Load(), err)
	}
	h.fetcher.body = []byte("<html><body>Plain page</body></html>")
	if w := h.request("POST", "/api/discover", []byte(`{"url":"https://example.com/"}`)); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"feeds":[]}` {
		t.Fatalf("empty discovery = %d %s", w.Code, w.Body.String())
	}
}

func TestDiscoverRequiresAdminAndValidRequest(t *testing.T) {
	h := newPortabilityHarness(t)
	const path = "/api/discover"
	for _, signedIn := range []bool{false, true} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"url":"https://example.com"}`))
		r.Header.Set("Origin", h.app.BaseURL)
		r.Header.Set("Content-Type", "application/json")
		want := 401
		if signedIn {
			r.AddCookie(h.cookie)
			want = 403
		}
		w := httptest.NewRecorder()
		h.handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d, want %d", w.Code, want)
		}
	}
	for _, body := range []string{`{"url":"file:///example"}`, `{"url":"https://example.com","accept_language":"bad\nheader"}`, `{"url":"https://example.com","mode":"browser"}`} {
		if w := h.request("POST", path, []byte(body)); w.Code != 422 && w.Code != 400 {
			t.Fatalf("invalid request = %d", w.Code)
		}
	}
	if h.fetcher.calls.Load() != 0 {
		t.Fatal("invalid input fetched a page")
	}
}
