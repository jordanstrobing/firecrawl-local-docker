package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// engine calls Firecrawl Local's API with the token of the agent that called
// the tool.
type engine struct {
	*supervisor
	bearer string
}

// document is a scraped page.
type document struct {
	Markdown   string   `json:"markdown"`
	Screenshot string   `json:"screenshot"`
	Warning    string   `json:"warning"`
	HTML       string   `json:"rawHtml"`
	Blocked    bool     `json:"blocked"`
	buttons    []string // that may show more
	start      int      // where the address points to in it
	Metadata   struct {
		Title      string `json:"title"`
		SourceURL  string `json:"sourceURL"`
		URL        string `json:"url"`
		StatusCode int    `json:"statusCode"`
		PDFPages   int    `json:"numPages"`
	} `json:"metadata"`
}

// problem says why a page has nothing usable, or "" if it does. The API
// reports success for all of these.
func (d *document) problem() string {
	switch {
	case d.Metadata.StatusCode >= 400:
		return fmt.Sprintf("the site answered HTTP %d, so this is its error page", d.Metadata.StatusCode)
	case d.Blocked:
		return "the site refuses to answer this server, and will again. Look for the same information elsewhere, or in a public copy, which may be at https://web.archive.org/web/" + d.Metadata.SourceURL
	case strings.TrimSpace(d.Markdown) == "" && d.Screenshot == "":
		return "the page came back empty. browse shows what a person would see there"
	}
	return ""
}

func (d *document) lighten() {
	d.Markdown = lighten(d.Markdown, cmp.Or(d.Metadata.URL, d.Metadata.SourceURL))
}

func (e *engine) call(ctx context.Context, method, path string, body, result any) error {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.url.JoinPath(path).String(), payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", e.bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return errTooSlow
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var refusal struct{ Error string }
		if json.NewDecoder(resp.Body).Decode(&refusal) != nil || refusal.Error == "" {
			refusal.Error = resp.Status
		}
		return errors.New(refusal.Error)
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		if ctx.Err() != nil {
			return errTooSlow
		}
		return err
	}
	return nil
}

// scrape reads one page, working around what Firecrawl Local 0.1.1 gets wrong.
func (e *engine) scrape(ctx context.Context, options map[string]any) (*document, error) {
	generation := e.current()
	doc, err := e.scrapeOnce(ctx, options)
	if (err != nil && lostBrowser(err.Error())) || (err == nil && lostBrowser(doc.Warning)) {
		e.restart(generation, "it lost its browser")
		if e.ready(ctx, generation) == nil {
			doc, err = e.scrapeOnce(ctx, options)
		}
	}
	// It tells sites that it takes markdown, and some, such as react.dev,
	// answer that with a 404: https://github.com/firecrawl/firecrawl/issues/5956
	if err == nil && (doc.Metadata.StatusCode == http.StatusNotFound || doc.Metadata.StatusCode == http.StatusNotAcceptable) {
		again := maps.Clone(options)
		again["headers"] = map[string]string{"Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"}
		if second, err := e.scrapeOnce(ctx, again); err == nil && second.problem() == "" {
			doc = second
		}
	}
	if err == nil && options["waitFor"] == nil && doc.Metadata.StatusCode < 400 && stillLoading(doc.Markdown) {
		slower := maps.Clone(options)
		slower["waitFor"] = 3000
		if second, err := e.scrapeOnce(ctx, slower); err == nil && len(second.Markdown) > len(doc.Markdown) {
			doc = second
		}
	}
	return doc, err
}

// scrapePatiently also tries once more, a little later, if the site says that
// it's getting too many requests or is overloaded.
func (e *engine) scrapePatiently(ctx context.Context, options map[string]any) (*document, error) {
	doc, err := e.scrape(ctx, options)
	if err != nil || (doc.Metadata.StatusCode != http.StatusTooManyRequests && doc.Metadata.StatusCode != http.StatusServiceUnavailable) {
		return doc, err
	}
	select {
	case <-ctx.Done():
		return doc, nil
	case <-time.After(patience):
	}
	if again, err := e.scrape(ctx, options); err == nil {
		return again, nil
	}
	return doc, nil
}

var patience = 5 * time.Second

var loading = regexp.MustCompile(`(?i)\b(loading|please wait|enable javascript|interactive)\b`)

// stillLoading reports whether a page seems to have been read before its
// content arrived: there's nothing, or a bit that says so.
func stillLoading(markdown string) bool {
	return strings.TrimSpace(markdown) == "" || len(markdown) < 500 && loading.MatchString(markdown)
}

func (e *engine) scrapeOnce(ctx context.Context, options map[string]any) (*document, error) {
	var answer struct{ Data document }
	if err := e.call(ctx, http.MethodPost, "v2/scrape", options, &answer); err != nil {
		return nil, err
	}
	if options["onlyMainContent"] == true {
		answer.Data.lighten()
	}
	answer.Data.buttons, answer.Data.HTML = usefulButtons(answer.Data.HTML), ""
	return &answer.Data, nil
}

// links lists a site's URLs.
func (e *engine) links(ctx context.Context, start, search string) ([]string, error) {
	var answer struct{ Links []struct{ URL string } }
	if err := e.call(ctx, http.MethodPost, "v2/map", map[string]any{"url": start, "search": search}, &answer); err != nil {
		return nil, err
	}
	urls := make([]string, len(answer.Links))
	for i, link := range answer.Links {
		urls[i] = link.URL
	}
	return urls, nil
}

// similar finds pages of the site with an address like that of a missing page.
// Agents often guess addresses, and the right one is usually close.
func (e *engine) similar(ctx context.Context, missing string) []string {
	u, err := url.Parse(missing)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	home := u.ResolveReference(&url.URL{Path: "/"}).String()
	urls, err := e.links(ctx, home, "")
	if err != nil {
		return nil
	}
	name := words(path.Base(u.Path))
	var candidates []passage
	for _, link := range urls {
		if link != missing && strings.HasPrefix(link, home) && slices.ContainsFunc(words(link), func(w string) bool { return slices.Contains(name, w) }) {
			candidates = append(candidates, passage{text: link})
		}
	}
	found := rank(candidates, u.Path, 0)
	var closest []string
	for _, p := range found[:min(5, len(found))] {
		closest = append(closest, p.text)
	}
	return closest
}

var (
	buttonTag  = regexp.MustCompile(`(?is)<button\b[^>]*>(.*?)</button>|<\w+\b[^>]*\brole="?(?:tab|button)\b[^>]*>([^<]{1,60})<|<input\b[^>]*\btype="?(password)\b`)
	showsMore  = regexp.MustCompile(`(?i)^(load|show|view|see|fetch)( \w+)? (more|all|older|next|results|details)\b|^(more|next|next page|older|search|filters?|apply|continue|submit|calculate|closed|sign in|log in)$|\b(calculate|estimate)\b`)
	scriptText = regexp.MustCompile(`(?is)<(script|style|svg)\b.*?</(script|style|svg)>`)
)

// usefulButtons lists the buttons of a page that may show more of it. Its
// markdown doesn't have them, so an agent wouldn't know.
func usefulButtons(page string) []string {
	var names []string
	page = scriptText.ReplaceAllString(page, "")
	for _, m := range buttonTag.FindAllStringSubmatch(page, -1) {
		name := strings.Join(strings.Fields(html.UnescapeString(anyTag.ReplaceAllString(m[1]+m[2], " "))), " ")
		if m[3] != "" {
			name = "Password"
		} else if !showsMore.MatchString(name) || len(name) > 40 {
			continue
		}
		if !slices.Contains(names, name) && len(names) < 6 {
			names = append(names, name)
		}
	}
	if slices.Equal(names, []string{"Search"}) {
		return nil // nearly every site has one
	}
	return names
}
