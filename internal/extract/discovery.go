package extract

import (
	"bytes"
	"errors"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

// FeedLink is a declaration by the page, not a verified subscription.
type FeedLink struct {
	Title  string `json:"title"`
	Format string `json:"format"`
	URL    string `json:"url"`
}

const maxFeedLinks = 32

// DiscoverFeeds reads only declarations in the document head. Resolve them
// against the final response URL and the first base href, even if the base
// comes after a link. No candidate is fetched here.
func DiscoverFeeds(body []byte, effective string) ([]FeedLink, error) {
	base, err := url.Parse(effective)
	if err != nil || base.Hostname() == "" {
		return nil, errors.New("invalid page address")
	}
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("could not parse the page")
	}
	links := []FeedLink{}
	var head *html.Node
	for n := range doc.Descendants() {
		if n.Type == html.ElementNode && n.Data == "head" {
			head = n
			break
		}
	}
	if head == nil {
		return links, nil
	}
	for n := range head.ChildNodes() {
		if n.Type == html.ElementNode && n.Data == "base" && slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == "href" }) {
			if raw := strings.TrimSpace(attr(n, "href")); len(raw) <= 4096 {
				if resolved, err := base.Parse(raw); err == nil {
					base = resolved
				}
			}
			break
		}
	}
	seen := make(map[string]bool)
	for n := range head.ChildNodes() {
		if n.Type != html.ElementNode || n.Data != "link" {
			continue
		}
		rel := strings.Fields(strings.ToLower(attr(n, "rel")))
		if !slices.Contains(rel, "alternate") || slices.Contains(rel, "stylesheet") {
			continue
		}
		media, _, _ := strings.Cut(attr(n, "type"), ";")
		var format string
		switch strings.ToLower(strings.TrimSpace(media)) {
		case "application/rss+xml":
			format = "RSS"
		case "application/atom+xml":
			format = "Atom"
		default:
			continue
		}
		raw := strings.TrimSpace(attr(n, "href"))
		if len(raw) > 4096 || strings.HasPrefix(raw, "#") {
			continue
		}
		address := URL(base, raw)
		if address == "" || len(address) > 4096 || seen[address] {
			continue
		}
		seen[address] = true
		title := strings.Join(strings.Fields(attr(n, "title")), " ")
		if len(title) > 200 {
			title = ""
		}
		links = append(links, FeedLink{Title: title, Format: format, URL: address})
		if len(links) == maxFeedLinks {
			break
		}
	}
	return links, nil
}
