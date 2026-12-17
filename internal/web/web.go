package web

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"rss-workshop/internal/auth"
	"rss-workshop/internal/browser"
	"rss-workshop/internal/diagnostics"
	"rss-workshop/internal/extract"
	"rss-workshop/internal/feed"
	"rss-workshop/internal/fetch"
	"rss-workshop/internal/filter"
	"rss-workshop/internal/model"
	"rss-workshop/internal/notify"
	"rss-workshop/internal/scheduler"
	"rss-workshop/internal/store"
)

//go:embed templates/* assets/*
var files embed.FS

type App struct {
	Browsers  *browser.Pool
	Store     *store.Store
	Scheduler *scheduler.Scheduler
	Auth      *auth.Auth
	BaseURL   string
	Version   string
	// MetricsToken enables GET /metrics. Blank leaves the route returning 404,
	// so counters labelled with feed titles are never published by default.
	MetricsToken string
	// Notifier is the configured health notification channel, or nil when
	// notifications are off.
	Notifier *notify.Notifier

	testMu   sync.Mutex
	lastTest time.Time
}

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if e := a.Store.DB.PingContext(ctx); e != nil {
			http.Error(w, "database unavailable", 503)
			return
		}
		w.Write([]byte("ok\n"))
	})
	mux.Handle("GET /assets/", http.FileServer(http.FS(files)))
	tmpl := template.Must(template.ParseFS(files, "templates/index.html"))
	version := a.Version
	if version == "" {
		version = "dev"
	}
	// The editor renders these bounds and rejects oversized filters before saving.
	// They come from internal/filter so the UI cannot drift from the validator.
	// The quiet thresholds come from internal/model for the same reason, so
	// the select offers exactly the values validate accepts.
	page := struct {
		Version                                               string
		MaxKeywords, MaxNodes, MaxDepth, MaxKeywordCharacters int
		MaxRuns, MaxArticles                                  int
		QuietDays, QuietIntervals, QuietNever                 int
		QuietDayChoices                                       []int
		MaxCleanupRules                                       int
	}{version, filter.MaxKeywords, filter.MaxNodes, filter.MaxDepth, filter.MaxKeywordCharacters, store.MaxRuns, scheduler.MaxArticlesPerRun,
		int(model.QuietFloor / (24 * time.Hour)), model.QuietIntervals, model.QuietNever, model.QuietDayChoices, extract.MaxCleanupRules}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = tmpl.Execute(w, page)
	})
	mux.HandleFunc("GET /feeds/{id}", a.rss)
	mux.HandleFunc("POST /api/login", a.login)
	mux.HandleFunc("GET /api/session", a.protect(func(w http.ResponseWriter, r *http.Request) {
		s, _ := a.Auth.Get(r)
		reply(w, 200, map[string]string{"csrf": s.CSRF})
	}))
	mux.HandleFunc("POST /api/logout", a.protect(func(w http.ResponseWriter, r *http.Request) {
		a.Auth.Logout(w, r)
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/feeds", a.protect(a.list))
	mux.HandleFunc("POST /api/feeds", a.protect(a.save))
	mux.HandleFunc("PUT /api/feeds/{id}", a.protect(a.save))
	mux.HandleFunc("DELETE /api/feeds/{id}", a.protect(a.remove))
	mux.HandleFunc("POST /api/feeds/{id}/refresh", a.protect(a.refresh))
	mux.HandleFunc("POST /api/feeds/{id}/enabled", a.protect(a.setEnabled))
	mux.HandleFunc("GET /api/feeds/{id}/runs", a.protect(a.runs))
	mux.HandleFunc("POST /api/feeds/{id}/rotate-token", a.protect(a.rotateToken))
	mux.HandleFunc("POST /api/preview", a.protect(a.preview))
	mux.HandleFunc("POST /api/discover", a.protect(a.discover))
	mux.HandleFunc("GET /api/filters", a.protect(a.listFilters))
	mux.HandleFunc("POST /api/filters", a.protect(a.saveFilter))
	mux.HandleFunc("PUT /api/filters/{id}", a.protect(a.saveFilter))
	mux.HandleFunc("DELETE /api/filters/{id}", a.protect(a.removeFilter))
	mux.HandleFunc("POST /api/notifications/test", a.protect(a.testNotification))
	// Not under /api and not session-authenticated: a scraper presents a bearer
	// token instead. The handler returns 404 when no token is configured.
	mux.HandleFunc("GET /metrics", a.metrics)
	mux.HandleFunc("GET /api/opml", a.protect(a.exportOPML))
	mux.HandleFunc("GET /api/recipes/export", a.protect(a.exportRecipes))
	mux.HandleFunc("POST /api/recipes/preview", a.protect(a.previewRecipes))
	mux.HandleFunc("POST /api/recipes/import", a.protect(a.importRecipes))
	mux.HandleFunc("POST /api/selector/snapshot", a.protect(a.selectorSnapshot))
	mux.HandleFunc("GET /selector/frame", a.selectorFrame)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' https: http:; frame-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != "GET" && r.Method != "HEAD" {
			if !a.acceptsOrigin(r) {
				reply(w, 403, map[string]string{"error": "cross-origin request rejected; open the app at the address set in PUBLIC_BASE_URL"})
				return
			}
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "JSON required", 415)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// Port forwarding can rewrite Host while preserving the browser's Origin.
// Sec-Fetch-Site is browser-controlled: a page on another port sends same-site,
// not same-origin. Only accept a different port when that signal is present,
// and keep the configured scheme and hostname as the trust boundary.
func (a *App) acceptsOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == a.BaseURL && origin != "" {
		return true
	}
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	base, err := url.Parse(a.BaseURL)
	return err == nil && u.Scheme == base.Scheme && strings.EqualFold(u.Hostname(), base.Hostname())
}
func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func failure(w http.ResponseWriter, status int, e error) {
	reply(w, status, map[string]string{"error": e.Error()})
}

const maxRequestBytes = 64 << 10

// maxFilterIDsBytes is the room feed saves and previews allow beyond
// maxRequestBytes for their filter_ids list. validate() sizes a configuration
// without it, so a recipe that imports within the limit can still be saved
// from the editor with its full library filter selection.
// Each ID is 48 hex characters, quoted and comma-separated.
const maxFilterIDsBytes = len(`,"filter_ids":[]`) + store.MaxFiltersPerFeed*(48+3)

// Allow the editor's original state in addition to a full-size recipe.
const maxEditorStateBytes = len(`,"loaded_enabled":false,"loaded_version":9223372036854775807`)

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	return decodeWithin(w, r, v, maxRequestBytes)
}

func decodeWithin(w http.ResponseWriter, r *http.Request, v any, limit int) error {
	r.Body = http.MaxBytesReader(w, r.Body, int64(limit))
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return e
	}
	if e := d.Decode(new(any)); e != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}
func (a *App) protect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, ok := a.Auth.Get(r)
		if !ok {
			http.Error(w, "sign in required", 401)
			return
		}
		if r.Method != "GET" && !auth.CheckCSRF(s, r.Header.Get("X-CSRF-Token")) {
			http.Error(w, "invalid CSRF token", 403)
			return
		}
		next(w, r)
	}
}
func (a *App) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	if e := decode(w, r, &in); e != nil {
		http.Error(w, "invalid login request", 400)
		return
	}
	s, e := a.Auth.Login(in.Password)
	if e != nil {
		// A self-hosted instance is often reachable from a LAN or a proxy, so a
		// run of these is the signal an operator wants. The attempted password
		// is never logged, only that one was rejected and from where.
		//
		// Throttled attempts are logged at debug instead. They are rejected
		// before any password check, so an unauthenticated client can produce
		// them as fast as it can open connections; at warn they would let anyone
		// fill the host's disk with log lines that carry no extra signal. A real
		// password rejection costs a bcrypt comparison, which the same limiter
		// caps at ten per minute.
		if errors.Is(e, auth.ErrThrottled) {
			slog.Debug("login throttled", "remote", clientAddr(r))
		} else {
			slog.Warn("login rejected", "remote", clientAddr(r), "error", e)
		}
		failure(w, 401, e)
		return
	}
	slog.Info("admin signed in", "remote", clientAddr(r))
	a.Auth.Cookie(w, s)
	reply(w, 200, map[string]string{"csrf": s.CSRF})
}

// readerLinks fills the public RSS and Atom URLs for a feed. Both the library
// listing and the OPML export hand these to readers, so they are derived here
// once rather than reassembled from the token at each call site.
func (a *App) readerLinks(f *model.Feed) {
	f.RSSURL = a.BaseURL + "/feeds/" + f.RSSToken + ".xml"
	f.AtomURL = a.BaseURL + "/feeds/" + f.RSSToken + ".atom"
}

// version is the build identity reported to readers in the RSS generator.
func (a *App) version() string {
	if a.Version == "" {
		return "dev"
	}
	return a.Version
}

// clientAddr reports who made a request without trusting a forwarded header,
// which any client can set. Behind a reverse proxy this is the proxy.
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a *App) list(w http.ResponseWriter, r *http.Request) {
	fs, e := a.Store.List(r.Context())
	if e != nil {
		http.Error(w, "database read failed", 500)
		return
	}
	due := 0
	now := time.Now()
	for i := range fs {
		a.readerLinks(&fs[i])
		if fs[i].Enabled && !fs[i].NextRun.After(now) {
			due++
		}
		// A held feed's stored schedule says it is due, so without this the
		// card would show a past next refresh and no reason.
		fs[i].Held = fs[i].Enabled && a.Scheduler.Held(fs[i].ID)
		fs[i].Quiet = !fs[i].Held && fs[i].IsQuiet(now)
	}
	active, limit := a.Scheduler.Stats()
	solverActive, solverLimit := 0, 0
	if a.Scheduler.FlareSolverr != nil {
		solverActive, solverLimit = a.Scheduler.FlareSolverr.Stats()
	}
	reply(w, 200, map[string]any{"feeds": fs, "active": active, "capacity": limit, "due": due, "browser": a.browserStats(), "flaresolverr": map[string]int{"active": solverActive, "capacity": solverLimit},
		"notifications": a.Notifier.Kind()})
}

// testInterval spaces the dashboard's test notifications. Each is a request to
// the configured service, so a script or a repeated click must not be able to
// make this server send them continuously.
const testInterval = 10 * time.Second

// testNotification sends a fixed message with no feed data through the
// configured channel and reports the outcome in words that never include the
// endpoint or its token.
func (a *App) testNotification(w http.ResponseWriter, r *http.Request) {
	if e := decode(w, r, &struct{}{}); e != nil {
		failure(w, 400, e)
		return
	}
	if a.Notifier == nil {
		failure(w, 409, errors.New("notifications are off: set NOTIFY_URL, in .env for Docker Compose or exported for a native run, then recreate the container with docker compose up -d or start the native server again; see docs/operations.md#notifications"))
		return
	}
	a.testMu.Lock()
	wait := testInterval - time.Since(a.lastTest)
	if !a.lastTest.IsZero() && wait > 0 {
		a.testMu.Unlock()
		seconds := int((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		failure(w, 429, fmt.Errorf("a test notification was just sent; try again in %d seconds", seconds))
		return
	}
	a.lastTest = time.Now()
	a.testMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if e := a.Notifier.Test(ctx); e != nil {
		failure(w, 502, fmt.Errorf("test notification failed: %w", e))
		return
	}
	reply(w, 200, map[string]bool{"sent": true})
}

// trimRecipe removes the space around a submitted User-Agent, as
// FETCH_USER_AGENT's is, and around an Accept-Language, so the trimmed values
// are what validate checks, what a preview sends and what is stored. Every
// handler that accepts a recipe calls it before validating, which refuses a
// value with space around it. Cleanup rules are entered one per line, so the
// space around each and blank lines are dropped the same way. A line break
// inside a rule is left for validate to refuse: splitting the rule would
// change what it removes.
func trimRecipe(r *model.Recipe) {
	r.UserAgent, _ = fetch.CheckUserAgent(r.UserAgent)
	r.AcceptLanguage = strings.TrimSpace(r.AcceptLanguage)
	var rules []string
	for _, rule := range r.Remove {
		if rule = strings.TrimSpace(rule); rule != "" {
			rules = append(rules, rule)
		}
	}
	r.Remove = rules
}
func validate(f model.Feed) error {
	if strings.TrimSpace(f.Title) == "" || len(f.Title) > 200 {
		return errors.New("feed title is required (maximum 200 characters)")
	}
	if len(f.URL) > 4096 {
		return errors.New("source URL is too long")
	}
	if e := fetch.ValidateURL(f.URL); e != nil {
		return e
	}
	if f.Interval < 60 || f.Interval > 604800 {
		return errors.New("refresh interval must be 60–604800 seconds")
	}
	if e := model.ValidateQuietDays(f.Recipe.QuietDays); e != nil {
		return e
	}
	// Archives have a larger total limit, but each configuration must still fit
	// the editor's save request so an imported paused feed can be resumed.
	// Include the longer false spelling for enabled and the optional one-time
	// history action, so a boundary-sized imported recipe remains editable.
	payload := struct {
		portableFeed
		Enabled               bool `json:"enabled"`
		ApplyFiltersToHistory bool `json:"apply_filters_to_history"`
	}{portableFeed: portableFeed{Title: f.Title, URL: f.URL, Interval: f.Interval, Recipe: f.Recipe}}
	data, err := json.Marshal(payload)
	if err != nil || len(data) > maxRequestBytes {
		return errors.New("feed configuration exceeds the 64 KiB editor limit")
	}
	return extract.Validate(f.Recipe)
}

// validateNew applies the checks that only a selector entered in this save
// has to pass (extract.ValidateNew), which validate leaves out because
// imports and library filter edits use it for recipes nobody is editing. The
// stored recipe is read only when the submitted one has such a selector, and
// outside the transaction. The editor's version check guards against a
// concurrent change before the save. Legacy clients omit that check.
func (a *App) validateNew(ctx context.Context, f model.Feed) error {
	e := extract.ValidateNew(f.Recipe, nil)
	if e == nil {
		return nil
	}
	if f.ID != "" {
		stored, err := a.Store.Get(ctx, f.ID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// The save reports a feed that no longer exists.
			return nil
		case err != nil:
			return err
		}
		if e = extract.ValidateNew(f.Recipe, &stored.Recipe); e == nil {
			return nil
		}
	}
	return &store.InvalidError{Err: e}
}
func (a *App) save(w http.ResponseWriter, r *http.Request) {
	var in struct {
		model.Feed
		ApplyFiltersToHistory bool `json:"apply_filters_to_history"`
		// LoadedEnabled is the enabled value the editor opened with. When the
		// operator left the checkbox alone, the save keeps the stored value,
		// which a card's Pause or Resume may have changed since. Clients that
		// omit it, older ones included, set enabled as sent.
		LoadedEnabled *bool `json:"loaded_enabled"`
		LoadedVersion *int  `json:"loaded_version"`
	}
	if e := decodeWithin(w, r, &in, maxRequestBytes+maxFilterIDsBytes+maxEditorStateBytes); e != nil {
		failure(w, 400, e)
		return
	}
	f := in.Feed
	f.ID = r.PathValue("id")
	trimRecipe(&f.Recipe)
	if e := validate(f); e != nil {
		failure(w, 400, e)
		return
	}
	if e := a.validateNew(r.Context(), f); e != nil {
		a.saveFailure(w, r, e, false, "could not save feed")
		return
	}
	keep := f.ID != "" && in.LoadedEnabled != nil && *in.LoadedEnabled == f.Enabled
	id, e := a.Store.SaveWithOptions(r.Context(), f, store.SaveOptions{ApplyFiltersToHistory: in.ApplyFiltersToHistory, Validate: validate, KeepEnabled: keep, ExpectedVersion: in.LoadedVersion})
	if errors.Is(e, store.ErrStale) {
		failure(w, http.StatusConflict, errors.New("this feed changed while you were editing it. Copy your changes, then reload and reopen the feed before saving"))
		return
	}
	if e != nil {
		a.saveFailure(w, r, e, in.ApplyFiltersToHistory, "could not save feed")
		return
	}
	// The save made the feed due now, which a hold left by a failed write
	// would otherwise override until it expired.
	a.Scheduler.Retry(id)
	reply(w, 200, map[string]string{"id": id})
}

// setEnabled pauses or resumes a feed. Unlike a save it sends no recipe, so a
// card's stale copy of the feed cannot undo an edit saved from another tab,
// and the feed keeps its error, failure count and conditional-fetch
// validators. Readers see no change either way.
func (a *App) setEnabled(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if e := decode(w, r, &in); e != nil {
		failure(w, 400, e)
		return
	}
	if in.Enabled == nil {
		failure(w, 400, errors.New("enabled must be true or false"))
		return
	}
	id := r.PathValue("id")
	switch e := a.Store.SetEnabled(r.Context(), id, *in.Enabled); {
	case errors.Is(e, sql.ErrNoRows):
		http.NotFound(w, r)
		return
	case e != nil:
		http.Error(w, "could not update feed", 500)
		return
	}
	if *in.Enabled {
		// Resuming makes the feed due now; see save.
		a.Scheduler.Retry(id)
	}
	reply(w, 200, map[string]bool{"enabled": *in.Enabled})
}
func (a *App) remove(w http.ResponseWriter, r *http.Request) {
	if e := a.Store.Delete(r.Context(), r.PathValue("id")); e != nil {
		http.Error(w, "could not delete feed", 500)
		return
	}
	reply(w, 200, map[string]bool{"ok": true})
}
func (a *App) refresh(w http.ResponseWriter, r *http.Request) {
	f, e := a.Store.Get(r.Context(), r.PathValue("id"))
	if errors.Is(e, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if e != nil {
		// Not a 404: during a database outage the feed still exists.
		http.Error(w, "database read failed", 500)
		return
	}
	if !f.Enabled {
		http.Error(w, "resume this feed before refreshing", 409)
		return
	}
	if e = a.Store.Queue(r.Context(), f.ID); e != nil {
		http.Error(w, "could not queue refresh", 500)
		return
	}
	// Queued means queued: a hold left by a failed write would otherwise keep
	// the feed waiting for up to 17 hours whatever its schedule says.
	a.Scheduler.Retry(f.ID)
	reply(w, 202, map[string]bool{"queued": true})
}
func (a *App) preview(w http.ResponseWriter, r *http.Request) {
	var f model.Feed
	if e := decodeWithin(w, r, &f, maxRequestBytes+maxFilterIDsBytes); e != nil {
		failure(w, 400, e)
		return
	}
	trimRecipe(&f.Recipe)
	if e := validate(f); e != nil {
		failure(w, 400, e)
		return
	}
	// Preview the rules a refresh will apply: the editor's own rules merged
	// with the library filters it currently has selected.
	recipe, e := a.Store.EffectiveRecipe(r.Context(), f)
	if e == nil && len(f.FilterIDs) > 0 {
		f.Recipe = recipe
		if e = validate(f); e != nil {
			e = &store.InvalidError{Err: fmt.Errorf("with its library filters, %w", e)}
		}
	}
	if e != nil {
		a.saveFailure(w, r, e, false, "could not read library filters")
		return
	}
	p, e := a.Scheduler.Preview(r.Context(), f)
	if e != nil {
		code := 422
		if errors.Is(e, scheduler.ErrBusy) {
			code = 503
		}
		reply(w, code, map[string]any{"error": diagnostics.SafeText(e.Error(), 1000), "matches": p.Matches, "valid": p.Valid, "filtered": p.Filtered, "filter_examples": p.FilterExamples, "warnings": p.Warnings, "diagnostics": p.Diagnostics})
		return
	}
	reply(w, 200, p)
}

// A failed lookup cannot establish that a subscription no longer exists.
// Database errors may include sensitive details and must stay out of the body.
func readerUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	http.Error(w, "Feed temporarily unavailable", http.StatusServiceUnavailable)
}

func (a *App) rss(w http.ResponseWriter, r *http.Request) {
	path := r.PathValue("id")
	atom := strings.HasSuffix(path, ".atom")
	id := strings.TrimSuffix(path, ".xml")
	if atom {
		id = strings.TrimSuffix(path, ".atom")
	}
	f, e := a.Store.GetByToken(r.Context(), id)
	if errors.Is(e, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if e != nil {
		readerUnavailable(w)
		return
	}
	id = f.ID
	if f.LastSuccess.IsZero() {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Feed pending its first successful refresh", 503)
		return
	}
	items, e := a.Store.Items(r.Context(), id)
	if e != nil {
		readerUnavailable(w)
		return
	}
	var b []byte
	var etag string
	if atom {
		b, etag, e = feed.RenderAtom(f, items, a.BaseURL)
	} else {
		self := a.BaseURL + "/feeds/" + f.RSSToken + ".xml"
		// No version here: it would change every RSS feed's bytes, and make
		// every subscriber download a full copy, on each upgrade.
		b, etag, e = feed.Render(f, items, self, "RSS Workshop")
	}
	if e != nil {
		http.Error(w, "could not render feed", 500)
		return
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	if atom {
		w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
	}
	w.Header().Set("ETag", etag)
	// When the output last changed, not when the source was last fetched, so
	// a refresh that changes nothing keeps answering 304.
	modified := f.LastChanged
	if modified.IsZero() {
		modified = f.LastSuccess
	}
	w.Header().Set("Last-Modified", modified.UTC().Format(http.TimeFormat))
	w.Header().Set("Cache-Control", "private, max-age=60")
	for _, tag := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		tag = strings.TrimSpace(tag)
		if tag == "*" || strings.TrimPrefix(tag, "W/") == etag {
			w.WriteHeader(304)
			return
		}
	}
	// The ETag hashes the bytes, so it is the stronger validator and answers
	// first; this only runs for readers and caches that send no If-None-Match
	// at all, which today receive a full body on every poll. Second granularity
	// means a refresh within the same second as the client's timestamp would be
	// missed, so compare strictly.
	if r.Header.Get("If-None-Match") == "" {
		if since, err := http.ParseTime(r.Header.Get("If-Modified-Since")); err == nil {
			if !modified.UTC().Truncate(time.Second).After(since) {
				w.WriteHeader(304)
				return
			}
		}
	}
	w.Write(b)
}

func (a *App) rotateToken(w http.ResponseWriter, r *http.Request) {
	switch e := a.Store.RotateToken(r.Context(), r.PathValue("id")); {
	case errors.Is(e, sql.ErrNoRows):
		http.NotFound(w, r)
		return
	case e != nil:
		http.Error(w, "could not reset feed links", 500)
		return
	}
	reply(w, 200, map[string]bool{"ok": true})
}

func (a *App) browserStats() browser.Stats {
	if a.Browsers == nil {
		return browser.Stats{}
	}
	return a.Browsers.Stats()
}
