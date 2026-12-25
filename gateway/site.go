package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// searchSite finds passages on a site without knowing the page. It ranks the
// addresses in the site's sitemaps, with the descriptions in its llms.txt, and
// reads the most promising ones. If they list only a few, it follows links.
func (t *tools) searchSite(ctx context.Context, e *engine, in siteInput) ([]mcp.Content, error) {
	if strings.TrimSpace(in.Find) == "" {
		return nil, errors.New("say what to find. To list a site's pages, use map_site")
	}
	in.URL = address(in.URL)
	limit := 20
	if in.Limit > 0 {
		limit = min(in.Limit, 50)
	}
	likely, known := e.likelyPages(ctx, in.URL, in.Find)
	var docs []*document
	followed := known < limit
	if !followed {
		docs = t.readAll(ctx, e, likely[:limit])
	} else {
		var err error
		if docs, err = e.follow(ctx, in.URL, limit); err != nil {
			return nil, err
		}
	}

	var pages []string
	var read []*document
	for _, doc := range docs {
		if doc != nil && doc.problem() == "" {
			pages, read = append(pages, doc.Markdown), append(read, doc)
		}
	}
	if len(read) == 0 {
		for _, doc := range docs {
			if doc != nil {
				return nil, errors.New(describe(doc, doc.problem()))
			}
		}
		return nil, errors.New("none of the site's pages could be read")
	}
	summary := fmt.Sprintf("Read the %d most likely pages of %d.", len(read), known)
	if followed {
		summary = fmt.Sprintf("Followed links and read %d pages.", len(read))
	}
	found := search(pages, in.Find, func(page int) string { return describe(read[page], "") })
	return text(summary + "\n\n" + cmp.Or(found, "Nothing on them matches. Try other words, or map_site to see the site's pages.")), nil
}

// readAll reads pages, a few at a time, until siteTime is up. Ones that failed
// are nil. It uses copies read a moment ago, so that a second question about a
// site is quick and doesn't load the site again.
func (t *tools) readAll(ctx context.Context, e *engine, urls []string) []*document {
	ctx, cancel := context.WithTimeout(ctx, siteTime)
	defer cancel()
	docs := make([]*document, len(urls))
	slots := make(chan struct{}, 5)
	var wg sync.WaitGroup
	for i, pageURL := range urls {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			options := readInput{URL: pageURL}.options()
			key := fmt.Sprint(options)
			if docs[i] = t.pages.get(key); docs[i] != nil {
				return
			}
			if doc, err := e.scrape(ctx, options); err == nil {
				docs[i] = doc
				t.pages.put(key, doc)
			}
		})
	}
	wg.Wait()
	return docs
}

// likelyPages ranks a section's pages by how well their address and
// description fit query. known is how many pages it chose from.
func (e *engine) likelyPages(ctx context.Context, start, query string) (likely []string, known int) {
	var urls []string
	var described map[string]string
	var wg sync.WaitGroup
	wg.Go(func() { urls, _ = e.links(ctx, start, "") })
	wg.Go(func() { described = e.descriptions(ctx, start) })
	wg.Wait()
	for u := range described {
		urls = append(urls, u)
	}

	section := sectionOf(start, urls)
	byName := map[string]string{} // for sites that list their pages under another address
	for u, description := range described {
		byName[pageName(u)] = description
	}
	seen := map[string]int{} // where in pages each one is, whatever its language
	var pages []passage
	for _, u := range urls {
		if !strings.HasPrefix(u, section) {
			continue
		}
		// The part all of these addresses share says nothing about any of them.
		name := strings.TrimPrefix(u, section)
		page := passage{section: name, text: cmp.Or(described[u], byName[pageName(u)])}
		plain := language.ReplaceAllString("/"+name, "/")
		if i, ok := seen[plain]; !ok {
			seen[plain] = len(pages)
			pages = append(pages, page)
		} else if described[u] != "" || strings.HasPrefix(name, "en/") || strings.Contains(name, "/en/") {
			pages[i] = page
		}
	}
	ranked := map[string]bool{}
	for _, p := range rank(pages, query) {
		ranked[p.section] = true
		likely = append(likely, section+p.section)
	}
	for _, p := range pages { // the others, in case there's room
		if !ranked[p.section] {
			likely = append(likely, section+p.section)
		}
	}
	return likely, len(pages)
}

func pageName(u string) string {
	name := path.Base(u)
	return strings.TrimSuffix(name, path.Ext(name))
}

// language matches the part of an address that names one, such as /en/ or /zh-CN/.
var language = regexp.MustCompile(`/[a-z]{2}([-_][A-Za-z]{2,4})?/`)

var indexEntry = regexp.MustCompile(`(?m)^\s*[-*] \[([^\]]+)\]\(([^)\s]+)\)(.*)$`)

// descriptions reads what the site's llms.txt says about each page. It can be
// at the root or in the folder of the documentation.
func (e *engine) descriptions(ctx context.Context, start string) map[string]string {
	found := map[string]string{}
	base, err := url.Parse(start)
	if err != nil {
		return found
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var folders []string
	for folder := base.Path; ; folder = path.Dir(folder) {
		folders = append(folders, folder)
		if len(folder) <= 1 {
			break
		}
	}
	indexes := make([]string, min(len(folders), 4)) // the root and up to 3 below it
	var wg sync.WaitGroup
	for i := range indexes {
		folder := folders[len(folders)-1-i]
		wg.Go(func() {
			address := base.ResolveReference(&url.URL{Path: path.Join("/", folder, "llms.txt")}).String()
			if doc, err := e.scrapeOnce(ctx, map[string]any{"url": address, "formats": []string{"markdown"}}); err == nil && doc.problem() == "" {
				indexes[i] = doc.Markdown
			}
		})
	}
	wg.Wait()
	for _, index := range indexes {
		for _, entry := range indexEntry.FindAllStringSubmatch(index, -1) {
			if link, err := base.Parse(entry[2]); err == nil {
				link.Fragment = ""
				found[strings.TrimSuffix(link.String(), ".md")] = entry[1] + entry[3]
			}
		}
	}
	return found
}

// follow reads up to limit pages by following links from start.
func (e *engine) follow(ctx context.Context, start string, limit int) ([]*document, error) {
	generation := e.current()
	options := readInput{}.options()
	delete(options, "url")
	var started struct{ ID string }
	if err := e.call(ctx, http.MethodPost, "v2/crawl", map[string]any{
		"url": start, "limit": limit, "maxConcurrency": 4, "scrapeOptions": options,
	}, &started); err != nil {
		return nil, err
	}
	job := "v2/crawl/" + started.ID
	defer func() { // stops it if it's still running
		_ = e.call(context.WithoutCancel(ctx), http.MethodDelete, job, nil, nil)
	}()

	deadline := time.Now().Add(siteTime)
	for {
		var crawl struct {
			Status string
			Data   []*document
			Errors []struct{ URL, Error string }
		}
		if err := e.call(ctx, http.MethodGet, job, nil, &crawl); err != nil {
			return nil, err
		}
		if crawl.Status != "scraping" || time.Now().After(deadline) {
			for _, doc := range crawl.Data {
				if lostBrowser(doc.Warning) {
					e.restart(generation, "it lost its browser") // for the next call
				}
			}
			if len(crawl.Data) == 0 && len(crawl.Errors) > 0 {
				return nil, errors.New(crawl.Errors[0].Error)
			}
			return crawl.Data, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
