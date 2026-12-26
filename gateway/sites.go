package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Some sites refuse programs or bury their text, but offer the same content
// through an API made for programs. read_page uses that for them.

var (
	stackQuestion = regexp.MustCompile(`^https?://((?:[\w-]+\.)?(?:stackoverflow|stackexchange|serverfault|superuser|askubuntu|mathoverflow|stackapps)\.(?:com|net))/(?:q|questions)/(\d+)`)
	stackAnswer   = regexp.MustCompile(`^https?://((?:[\w-]+\.)?(?:stackoverflow|stackexchange|serverfault|superuser|askubuntu|mathoverflow|stackapps)\.(?:com|net))/a/(\d+)`)
	xPost         = regexp.MustCompile(`^https?://(?:www\.|mobile\.)?(?:x|twitter)\.com/\w+/status/\d+`)
	npmPage       = regexp.MustCompile(`^https?://(?:www\.)?npmjs\.com/package/((?:@[\w.-]+/)?[\w.-]+)(?:/v/([\w.+-]+))?/?(?:[?#].*)?$`)
)

// official reads a page through its site's API. All results are nil if the
// page has to be read as a page.
func (t *tools) official(ctx context.Context, in readInput) (*document, []mcp.Content, error) {
	pageURL := address(in.URL)
	if m := npmPage.FindStringSubmatch(pageURL); m != nil {
		result, err := t.readLibrary(ctx, nil, libraryInput{Registry: "npm", Name: m[1], Version: m[2], Find: in.Find})
		return nil, result, err
	}
	if m := stackQuestion.FindStringSubmatch(pageURL); m != nil {
		return apiPage(pageURL)(question(ctx, m[1], m[2]))
	}
	if m := stackAnswer.FindStringSubmatch(pageURL); m != nil {
		return apiPage(pageURL)(questionOf(ctx, m[1], m[2]))
	}
	if m := xPost.FindStringSubmatch(pageURL); m != nil {
		return apiPage(pageURL)(post(ctx, pageURL))
	}
	if m := rawFile.FindStringSubmatch(pageURL); m != nil {
		return t.repositoryFile(ctx, pageURL, m[1], m[2], m[3])
	}
	m := githubPage.FindStringSubmatch(pageURL)
	if m == nil {
		return nil, nil, nil
	}
	repo, kind, rest, anchor := m[1], m[2], m[3], m[4]
	owner, _, _ := strings.Cut(repo, "/")
	for _, other := range notRepositories {
		if owner == other {
			return nil, nil, nil
		}
	}
	switch kind {
	case "":
		result, err := t.readLibrary(ctx, nil, libraryInput{Registry: "github", Name: repo, Find: in.Find})
		if err != nil {
			return nil, nil, nil // too large, for example: its page still works
		}
		return nil, result, nil
	case "tree":
		if unescaped, err := url.PathUnescape(rest); err == nil {
			rest = unescaped
		}
		ref, folder, _ := strings.Cut(strings.Trim(rest, "/"), "/")
		result, err := t.readLibrary(ctx, nil, libraryInput{Registry: "github", Name: repo, Version: ref, File: folder, Find: in.Find})
		if err != nil {
			return nil, nil, nil // a branch with a / in its name, for example
		}
		return nil, result, nil
	case "blob", "raw":
		return t.repositoryFile(ctx, pageURL, repo, rest, anchor)
	case "issues", "pull":
		number, err := strconv.Atoi(strings.TrimSuffix(rest, "/"))
		if err != nil {
			return nil, nil, nil // a list, or another tab
		}
		return apiPage(pageURL)(thread(ctx, repo, number))
	}
	return nil, nil, nil
}

func (t *tools) repositoryFile(ctx context.Context, pageURL, repo, where, anchor string) (*document, []mcp.Content, error) {
	doc, err := t.githubFile(ctx, repo, where, anchor)
	if err != nil {
		return nil, nil, err
	}
	doc.Metadata.SourceURL = pageURL
	return doc, nil, nil
}

// apiPage makes a page of an API's answer. If the API fails, the page itself
// may still work.
func apiPage(pageURL string) func(string, error) (*document, []mcp.Content, error) {
	return func(markdown string, err error) (*document, []mcp.Content, error) {
		if errors.Is(err, errMissing) {
			return nil, nil, fmt.Errorf("%s doesn't exist", pageURL)
		}
		if err != nil {
			return nil, nil, nil
		}
		doc := &document{Markdown: markdown}
		doc.Metadata.SourceURL = pageURL
		return doc, nil, nil
	}
}

var stackAPI = "https://api.stackexchange.com/2.3"

// Made with /filters/create: the fields of stackPost, with text as markdown.
const stackFilter = "!txd-fr7oQ9LZOH-0sHP(4bH0vFJ7efSahj*A8eXzNFz"

type stackPost struct {
	Title    string
	Score    int
	Link     string
	Body     string `json:"body_markdown"`
	Created  int64  `json:"creation_date"`
	Active   int64  `json:"last_activity_date"`
	Accepted bool   `json:"is_accepted"`
	Closed   string `json:"closed_reason"`
	Answers  int    `json:"answer_count"`
	Tags     []string
}

func stack(ctx context.Context, site, path string) ([]stackPost, error) {
	site = strings.TrimSuffix(strings.TrimSuffix(site, ".com"), ".stackexchange")
	query := url.Values{"site": {site}, "filter": {stackFilter}, "order": {"desc"}, "sort": {"votes"}, "pagesize": {"10"}}
	var answer struct {
		Items []stackPost
		Error string `json:"error_message"`
	}
	if err := fetchJSON(ctx, stackAPI+path+"?"+query.Encode(), &answer); err != nil {
		return nil, err
	}
	if len(answer.Items) == 0 {
		return nil, errMissing
	}
	return answer.Items, nil
}

func question(ctx context.Context, site, id string) (string, error) {
	asked, err := stack(ctx, site, "/questions/"+id)
	if err != nil {
		return "", err
	}
	q := asked[0]
	day := func(at int64) string { return time.Unix(at, 0).UTC().Format(time.DateOnly) }
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\nAsked %s, score %d, tagged %s.", html.UnescapeString(q.Title), day(q.Created), q.Score, strings.Join(q.Tags, ", "))
	if q.Closed != "" {
		fmt.Fprintf(&b, " Closed: %s.", q.Closed)
	}
	fmt.Fprintf(&b, "\n\n%s\n", nested(html.UnescapeString(q.Body)))
	if q.Answers == 0 {
		return b.String() + "\nNobody has answered it.\n", nil
	}
	answers, err := stack(ctx, site, "/questions/"+id+"/answers")
	if err != nil {
		return "", err
	}
	for _, a := range answers {
		accepted := ""
		if a.Accepted {
			accepted = ", accepted"
		}
		fmt.Fprintf(&b, "\n## Answer with score %d%s, last changed %s\n\n%s\n", a.Score, accepted, day(a.Active), nested(html.UnescapeString(a.Body)))
	}
	if q.Answers > len(answers) {
		fmt.Fprintf(&b, "\n(The best %d of %d answers.)\n", len(answers), q.Answers)
	}
	return strings.ReplaceAll(b.String(), "\r\n", "\n"), nil
}

// questionOf reads the question that an answer belongs to.
func questionOf(ctx context.Context, site, answer string) (string, error) {
	found, err := stack(ctx, site, "/answers/"+answer)
	if err != nil {
		return "", err
	}
	m := stackQuestion.FindStringSubmatch(found[0].Link)
	if m == nil {
		return "", errMissing
	}
	return question(ctx, site, m[2])
}

// post reads a post on X the way X lets other sites show it.
func post(ctx context.Context, address string) (string, error) {
	var shown struct {
		HTML   string
		Author string `json:"author_name"`
		URL    string `json:"author_url"`
	}
	query := url.Values{"url": {address}, "omit_script": {"true"}, "dnt": {"true"}}
	if err := fetchJSON(ctx, "https://publish.x.com/oembed?"+query.Encode(), &shown); err != nil {
		return "", err
	}
	text := embeddedLink.ReplaceAllStringFunc(shown.HTML, func(link string) string {
		m := embeddedLink.FindStringSubmatch(link)
		if strings.HasPrefix(m[2], "http") {
			return m[1]
		}
		return m[2]
	})
	text = strings.NewReplacer("<br>", "\n", "</p>", "\n\n").Replace(text)
	text = strings.TrimSpace(html.UnescapeString(anyTag.ReplaceAllString(text, "")))
	return fmt.Sprintf("# Post by %s (%s)\n\n%s\n\n(X shows other sites only the post itself, without replies, and cuts long ones off.)\n", shown.Author, shown.URL, text), nil
}

var (
	embeddedLink = regexp.MustCompile(`<a href="([^"?]*)[^"]*">([^<]*)</a>`)
	anyTag       = regexp.MustCompile(`<[^>]*>`)
)
