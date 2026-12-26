package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// searchSite finds passages on a site without knowing the page. It ranks the
// addresses in the site's sitemaps, with the descriptions in its llms.txt, and
// reads the most promising ones. If they list only a few, it follows links too.
func (t *tools) searchSite(ctx context.Context, e *engine, in siteInput) ([]mcp.Content, error) {
	if strings.TrimSpace(in.Find) == "" {
		return nil, errors.New("say what to find. To list a site's pages, use map_site")
	}
	in.URL = address(in.URL)
	limit := 20
	if in.Limit > 0 {
		limit = min(in.Limit, 50)
	}
	ctx, cancel := context.WithTimeout(ctx, siteTime)
	defer cancel()
	site := t.siteIndex(ctx, e, in.URL)
	site.urls = append(slices.Clone(site.urls), in.URL)
	var result siteResult
	asked := map[string]bool{}
	likely, known := likelyPages(site, in.URL, in.Find)
	// A few pages at a time, best first, to load no more than it takes. Sites
	// block visitors that load many.
	for ctx.Err() == nil {
		likely = slices.DeleteFunc(likely, func(u string) bool { return asked[u] })
		batch := likely[:min(5, len(likely), limit-len(asked))]
		if len(batch) == 0 {
			break
		}
		for _, u := range batch {
			asked[u] = true
		}
		docs := t.readAll(ctx, e, batch)
		result.add(docs)
		result.found = search(result.pages, in.Find)
		if answered(result.found) || result.refused {
			break
		}
		if known < fewPages { // there's no sitemap, or it's not all of the site
			for _, doc := range docs {
				site.urls = append(site.urls, doc.links()...)
			}
			likely, known = likelyPages(site, in.URL, in.Find)
		}
	}

	if len(result.read) == 0 {
		if result.refused {
			result.problem += ". It limits how much it serves, so don't retry within a few minutes"
		}
		return nil, errors.New("none of the site's pages could be read, for example " + result.problem)
	}
	summary := fmt.Sprintf("Read %d of the %d pages it could list, the likeliest first.", len(result.read), known)
	if result.failed > 0 {
		summary += fmt.Sprintf(" %d more couldn't be read, for example %s.", result.failed, result.problem)
	}
	if result.refused {
		summary += " The site limits how much it serves, so don't retry within a few minutes."
	}
	found := format(result.found, len(result.pages), func(page int) string { return describe(result.read[page], "") })
	return text(summary + "\n\n" + cmp.Or(found, "Nothing on them matches. Try other words, or map_site to see the site's pages.")), nil
}

const fewPages = 100

var linkTarget = regexp.MustCompile(`\]\(<?([^()\s<>]+)`)

// links are the pages that this one links to.
func (d *document) links() []string {
	if d == nil {
		return nil
	}
	base, err := url.Parse(cmp.Or(d.Metadata.URL, d.Metadata.SourceURL))
	if err != nil {
		return nil
	}
	var all []string
	for _, m := range linkTarget.FindAllStringSubmatch(d.Markdown, -1) {
		if link, err := base.Parse(m[1]); err == nil && link.Host == base.Host && !notPages.MatchString(link.Path) {
			link.Fragment, link.RawQuery = "", ""
			all = append(all, link.String())
		}
	}
	return all
}

var notPages = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|svg|webp|ico|css|js|zip|gz|bz2|xz|exe|dmg|mp[34]|webm|woff2?)$`)

// siteResult is what a site search has read so far.
type siteResult struct {
	read    []*document
	pages   []string // their text
	found   []passage
	failed  int
	problem string // of one that failed
	refused bool   // the site said that it's too much
}

func (r *siteResult) add(docs []*document) {
	for _, doc := range docs {
		if doc != nil && doc.problem() == "" {
			r.read, r.pages = append(r.read, doc), append(r.pages, doc.Markdown)
			continue
		}
		r.failed++
		if doc == nil {
			r.problem = "one that took too long"
			continue
		}
		r.problem = describe(doc, doc.problem())
		r.refused = r.refused || doc.Metadata.StatusCode == http.StatusTooManyRequests
	}
}

// readAll reads pages. Ones that failed are nil. It uses copies read a moment
// ago, so that a second question about a site is quick and doesn't load the
// site again.
func (t *tools) readAll(ctx context.Context, e *engine, urls []string) []*document {
	docs := make([]*document, len(urls))
	var wg sync.WaitGroup
	for i, pageURL := range urls {
		wg.Go(func() {
			options := readInput{URL: pageURL}.options()
			key := fmt.Sprint(options)
			if docs[i], _ = t.pages.get(key); docs[i] != nil {
				return
			}
			if doc, err := e.scrape(ctx, options); err == nil {
				docs[i] = doc
				if doc.problem() == "" {
					t.pages.put(key, doc)
				}
			}
		})
	}
	wg.Wait()
	return docs
}

// siteIndex is what a site says about its pages.
type siteIndex struct {
	urls      []string          // from its sitemaps, and links on the start page
	described map[string]string // from its llms.txt
}

// siteIndex gets a site's index, or uses the one from a moment ago: this is
// most of what a second question about a site would wait for.
func (t *tools) siteIndex(ctx context.Context, e *engine, start string) siteIndex {
	if site, ok := t.sites.get(start); ok {
		return site
	}
	var site siteIndex
	var wg sync.WaitGroup
	wg.Go(func() { site.urls, _ = e.links(ctx, start, "") })
	wg.Go(func() { site.described = e.descriptions(ctx, start) })
	wg.Wait()
	if len(site.urls) > 0 {
		t.sites.put(start, site)
	}
	return site
}

// likelyPages ranks a section's pages by how well their address and
// description fit query. known is how many pages it chose from.
func likelyPages(site siteIndex, start, query string) (likely []string, known int) {
	urls := append(slices.Clone(site.urls), slices.Sorted(maps.Keys(site.described))...)
	section := sectionOf(start, urls)
	about := map[string]string{} // by address, and by name for sites that list their pages under another one
	for u, description := range site.described {
		about[strings.TrimSuffix(u, "/")] = description
		about[pageName(u)] = description
	}
	seen := map[string]int{} // where in pages each one is, whatever its language
	var pages []passage
	for i, u := range urls {
		if !strings.HasPrefix(u, section) {
			continue
		}
		// The part all of these addresses share says nothing about any of them.
		name := strings.TrimSuffix(strings.TrimPrefix(u, section), "/")
		described := about[section+name]
		page := passage{offset: i, section: name, text: cmp.Or(described, about[pageName(u)])}
		plain := language.ReplaceAllString("/"+name, "/")
		if i, ok := seen[plain]; !ok {
			seen[plain] = len(pages)
			pages = append(pages, page)
		} else if described != "" || strings.HasPrefix(name, "en/") || strings.Contains(name, "/en/") {
			pages[i] = page
		}
	}
	ranked := map[int]bool{}
	for _, p := range rank(pages, query, 0) {
		ranked[p.offset] = true
		likely = append(likely, urls[p.offset])
	}
	for _, p := range pages { // the others, in case there's room
		if !ranked[p.offset] {
			likely = append(likely, urls[p.offset])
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
