package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
)

// engine calls Firecrawl Local's API with the token of the agent that called
// the tool.
type engine struct {
	*supervisor
	bearer string
}

// document is a scraped page.
type document struct {
	Markdown   string `json:"markdown"`
	Screenshot string `json:"screenshot"`
	Warning    string `json:"warning"`
	Blocked    bool   `json:"blocked"`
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
		return "the site blocked this server"
	case strings.TrimSpace(d.Markdown) == "" && d.Screenshot == "":
		return "the page came back empty"
	}
	return ""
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
	return doc, err
}

func (e *engine) scrapeOnce(ctx context.Context, options map[string]any) (*document, error) {
	var answer struct{ Data document }
	if err := e.call(ctx, http.MethodPost, "v2/scrape", options, &answer); err != nil {
		return nil, err
	}
	return &answer.Data, nil
}

type job struct {
	Status string
	Data   []document
	Errors []struct{ URL, Error string }
}
