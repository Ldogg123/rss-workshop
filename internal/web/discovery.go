package web

import (
	"errors"
	"net/http"
	"strings"

	"rss-workshop/internal/extract"
	"rss-workshop/internal/model"
	"rss-workshop/internal/scheduler"
)

func (a *App) discover(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL            string `json:"url"`
		UserAgent      string `json:"user_agent"`
		AcceptLanguage string `json:"accept_language"`
	}
	if err := decode(w, r, &in); err != nil {
		failure(w, 400, err)
		return
	}
	if len(in.URL) > 4096 {
		http.Error(w, "source URL is too long", 400)
		return
	}
	recipe := model.Recipe{Mode: "static", UserAgent: strings.TrimSpace(in.UserAgent), AcceptLanguage: strings.TrimSpace(in.AcceptLanguage)}
	page, err := a.Scheduler.Snapshot(r.Context(), in.URL, recipe)
	if err != nil {
		status := 422
		if errors.Is(err, scheduler.ErrBusy) {
			status = 503
		}
		failure(w, status, err)
		return
	}
	if page.Status != http.StatusOK {
		http.Error(w, "source did not return a complete page", 422)
		return
	}
	links, err := extract.DiscoverFeeds(page.Body, page.URL)
	if err != nil {
		failure(w, 422, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, 200, map[string]any{"feeds": links})
}
