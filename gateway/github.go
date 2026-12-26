package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/bits"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// githubToken is optional. It raises GitHub's limit from 60 requests an hour to
// 5,000, and lets agents read what it has access to.
var githubToken = os.Getenv("GITHUB_TOKEN")

var (
	githubAPI      = "https://api.github.com"
	githubArchives = "https://codeload.github.com"
)

type issue struct {
	Number   int
	Title    string
	Body     string
	State    string
	Reason   string    `json:"state_reason"`
	URL      string    `json:"html_url"`
	Created  time.Time `json:"created_at"`
	Closed   time.Time `json:"closed_at"`
	Comments int
	User     struct{ Login string }
	Pull     *struct {
		Merged *time.Time `json:"merged_at"`
	} `json:"pull_request"`
}

type comment struct {
	Body    string
	Created time.Time `json:"created_at"`
	Author  string    `json:"author_association"`
	User    struct{ Login string }
	Votes   struct {
		Up     int `json:"+1"`
		Down   int `json:"-1"`
		Heart  int
		Hooray int
	} `json:"reactions"`
}

// status is how an issue ended, if it did.
func (i *issue) status() string {
	kind := "Issue"
	if i.Pull != nil {
		kind = "Pull request"
		if i.Pull.Merged != nil {
			return kind + ", merged " + i.Pull.Merged.Format(time.DateOnly)
		}
	}
	if i.State != "closed" {
		return kind + ", open since " + i.Created.Format(time.DateOnly)
	}
	how := map[string]string{"completed": " as done", "not_planned": " as not planned", "duplicate": " as a duplicate"}[i.Reason]
	return kind + ", closed " + i.Closed.Format(time.DateOnly) + how
}

func (c *comment) heading() string {
	role := ""
	if c.maintainer() {
		role = ", maintainer"
	}
	return fmt.Sprintf("Comment by %s%s, %s", c.User.Login, role, c.Created.Format(time.DateOnly))
}

func (c *comment) maintainer() bool {
	return slices.Contains([]string{"OWNER", "MEMBER", "COLLABORATOR"}, c.Author)
}

// comments returns an issue's comments. Of more than 200 it's the first and the
// last ones: how it ended is at the end.
func (i *issue) comments(ctx context.Context, repo string) ([]comment, error) {
	address := fmt.Sprintf("%s/repos/%s/issues/%d/comments?per_page=100", githubAPI, repo, i.Number)
	var all, last []comment
	err := fetchJSON(ctx, address, &all)
	if err == nil && i.Comments > 100 {
		err = fetchJSON(ctx, fmt.Sprintf("%s&page=%d", address, (i.Comments+99)/100), &last)
	}
	return append(all, last...), err
}

// thread is an issue or pull request as a page.
func thread(ctx context.Context, repo string, number int) (string, error) {
	var i issue
	if err := fetchJSON(ctx, fmt.Sprintf("%s/repos/%s/issues/%d", githubAPI, repo, number), &i); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s. By %s.\n\n%s\n", i.Title, i.status(), i.User.Login, tidyPost(i.Body))
	if i.Pull != nil {
		fmt.Fprintf(&b, "\nIts changes: https://github.com/%s/pull/%d.diff\n", repo, number)
	}
	if i.Comments > 0 {
		replies, err := i.comments(ctx, repo)
		if err != nil {
			return "", err
		}
		for _, c := range replies {
			fmt.Fprintf(&b, "\n## %s\n\n%s\n", c.heading(), nested(tidyPost(c.Body)))
		}
		if i.Comments > len(replies) {
			fmt.Fprintf(&b, "\n(%d of %d comments: the first 100 and the last ones.)\n", len(replies), i.Comments)
		}
	}
	return b.String(), nil
}

var heading = regexp.MustCompile(`(?m)^#{1,4} `)

// nested puts the headings of a comment below the one that says who wrote it.
func nested(body string) string {
	return heading.ReplaceAllStringFunc(body, func(marks string) string { return "##" + marks })
}

type issuesInput struct {
	Repo string `json:"repo" jsonschema:"owner/name on GitHub"`
	Find string `json:"find" jsonschema:"the error message as it is, or the problem in a few words"`
}

// searchIssues finds issues about a problem and shows what came of them.
func (t *tools) searchIssues(ctx context.Context, _ *engine, in issuesInput) ([]mcp.Content, error) {
	repo := strings.Trim(strings.TrimSuffix(strings.TrimPrefix(address(in.Repo), "https://"), ".git"), "/")
	repo = strings.TrimPrefix(repo, "github.com/")
	if !repository.MatchString(repo) {
		return nil, fmt.Errorf("repo must be like owner/name, not %q", in.Repo)
	}
	if strings.TrimSpace(in.Find) == "" {
		return nil, errors.New("say what to find")
	}
	found, err := findIssues(ctx, repo, in.Find)
	if errors.Is(err, errRefused) { // it doesn't know the name: the project may have a new one
		var moved struct {
			Name string `json:"full_name"`
		}
		if fetchJSON(ctx, githubAPI+"/repos/"+repo, &moved) != nil {
			return nil, fmt.Errorf("GitHub has no public repository %s. Find it with your web search", repo)
		}
		repo = moved.Name
		found, err = findIssues(ctx, repo, in.Find)
	}
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return text(fmt.Sprintf("No issue or pull request in %s matches. Try fewer words, or ones an issue would use.", repo)), nil
	}

	pieces := []passage{}
	for n, i := range found {
		for _, p := range passages(n, i.Body) {
			p.section = i.Title
			pieces = append(pieces, p)
		}
		if strings.TrimSpace(i.Body) == "" {
			pieces = append(pieces, passage{page: n, section: i.Title})
		}
	}
	ranked := rank(pieces, in.Find, 0)
	var order []int
	best := map[int]passage{}
	for _, p := range ranked {
		if _, ok := best[p.page]; !ok {
			best[p.page] = p
			order = append(order, p.page)
		}
	}
	for n := range found { // the ones only a comment made GitHub find
		if _, ok := best[n]; !ok {
			order = append(order, n)
		}
	}

	var b strings.Builder
	for rank, n := range order[:min(len(order), 10)] {
		i := found[n]
		if rank == 3 {
			b.WriteString("Others:\n")
		}
		if rank >= 3 {
			fmt.Fprintf(&b, "%s %s. %s\n", i.URL, i.Title, i.status())
			continue
		}
		fmt.Fprintf(&b, "%s\n%s\n%s\n\n%s\n\n", i.URL, i.Title, i.status(), shorten(best[n].text, 1200))
		if i.Comments == 0 {
			continue
		}
		replies, err := i.comments(ctx, repo)
		if err != nil {
			fmt.Fprintf(&b, "(%d comments, not shown: %v)\n\n", i.Comments, err)
			continue
		}
		solved := telling(replies)
		if len(solved) == 0 {
			fmt.Fprintf(&b, "(%d comments, but none seems to solve it.)\n\n", i.Comments)
		}
		for _, c := range solved {
			fmt.Fprintf(&b, "%s:\n%s\n\n", c.heading(), shorten(tidyPost(c.Body), 900))
		}
	}
	return text(strings.TrimSpace(b.String())), nil
}

// findIssues asks GitHub in several ways until there's enough to choose from.
// It wants all of the words in an issue, so a long message may match nothing:
// then any of the words that stand out will do.
func findIssues(ctx context.Context, repo, problem string) ([]issue, error) {
	var found []issue
	seen := map[int]bool{}
	for _, query := range issueQueries(problem) {
		for _, kind := range []string{"issue", "pull-request"} {
			var page struct{ Items []issue }
			q := url.Values{"q": {query + " repo:" + repo + " is:" + kind}, "per_page": {"50"}}
			if githubToken != "" {
				q.Set("search_type", "hybrid")
			}
			if err := fetchJSON(ctx, githubAPI+"/search/issues?"+q.Encode(), &page); err != nil {
				if len(found) > 0 {
					return found, nil
				}
				return nil, err
			}
			for _, i := range page.Items {
				if !seen[i.Number] {
					seen[i.Number] = true
					i.Body = tidyPost(i.Body)
					found = append(found, i)
				}
			}
		}
		if len(found) >= 5 {
			break
		}
	}
	return found, nil
}

var hidden = regexp.MustCompile(snippet + `|<!--.*?-->`)

// tidyPost drops what GitHub doesn't show, such as the instructions of a template.
func tidyPost(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	return strings.TrimSpace(outsideCode(body, hidden, func([]string) string { return "" }))
}

var fixes = regexp.MustCompile(`(?i)\b(fix(ed|es)?|resolved?|solved?|solution|workaround|work around|released?|merged|upgrad(e|ing)|updat(e|ing) to|worked|works now|instead|root cause|caused by|duplicate of)\b`)

// unsolved is what comments say that ask for a fix instead of giving one.
var unsolved = regexp.MustCompile(`(?i)\b(any (updates?|news|fix|solution|workaround|progress|chance)|same (issue|problem|error|here)|me too|still (happen|see|get|hav|broken|not|an issue)|not (yet )?(been )?(fixed|resolved|solved)|(didn't|doesn't|did not|does not) (work|help|fix|solve))`)

var quoted = regexp.MustCompile(`(?m)^>.*$`)

// telling picks the comments most likely to say how a problem was solved.
func telling(replies []comment) []comment {
	type scored struct {
		at    int
		score int
	}
	var all []scored
	for n, c := range replies {
		said := quoted.ReplaceAllString(tidyPost(c.Body), "")
		if strings.HasSuffix(c.User.Login, "[bot]") || strings.TrimSpace(said) == "" {
			continue
		}
		s := scored{n, min(len(fixes.FindAllString(said, -1)), 3)}
		s.score += min(bits.Len(uint(max(0, c.Votes.Up+c.Votes.Heart+c.Votes.Hooray-c.Votes.Down))), 5)
		if unsolved.MatchString(said) {
			s.score -= 3
		}
		if c.maintainer() {
			s.score += 2
		}
		if n == len(replies)-1 && len(said) > 40 {
			s.score++
		}
		if strings.Contains(said, "```") {
			s.score++
		}
		if s.score > 0 {
			all = append(all, s)
		}
	}
	slices.SortStableFunc(all, func(a, b scored) int { return cmp.Compare(b.score, a.score) })
	all = all[:min(len(all), 3)]
	slices.SortFunc(all, func(a, b scored) int { return cmp.Compare(a.at, b.at) })
	var kept []comment
	for _, s := range all {
		kept = append(kept, replies[s.at])
	}
	return kept
}

var (
	repository = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	term       = regexp.MustCompile(`[\p{L}\d_][\p{L}\d_.-]*[\p{L}\d_]`)
	// Parts of a message that are different for everyone.
	personal = regexp.MustCompile(`(?:https?://|[A-Za-z]:\\|~?/)\S+|\b0x[0-9a-fA-F]+\b|\b[0-9a-f]{12,}\b|\d{4}-\d\d-\d\d\S*`)
)

// issueQueries are what to ask GitHub about a problem, the strictest first.
func issueQueries(problem string) []string {
	var terms []string
	for _, word := range term.FindAllString(personal.ReplaceAllString(problem, " "), -1) {
		if len(word) > 1 && !stopWords[stem(strings.ToLower(word))] && !slices.Contains(terms, word) && !slices.Contains([]string{"AND", "OR", "NOT"}, word) {
			terms = append(terms, word)
		}
	}
	if len(terms) == 0 {
		return []string{shorten(problem, 200)}
	}
	queries := []string{strings.Join(terms[:min(len(terms), 8)], " ")}
	if len(terms) > 1 {
		// Names from code and long words say the most. GitHub takes up to 5 ORs.
		weight := func(word string) int {
			n := min(len(word), 12)
			if strings.ContainsAny(word, "_.") || inWord.MatchString(word) {
				n += 10
			}
			return n
		}
		slices.SortStableFunc(terms, func(a, b string) int { return cmp.Compare(weight(b), weight(a)) })
		queries = append(queries, strings.Join(terms[:min(len(terms), 6)], " OR "))
	}
	return queries
}

// repoLibrary treats a repository like a package, so that agents can search and
// compare any version of it.
func repoLibrary(ctx context.Context, name string) (*library, error) {
	name = strings.TrimPrefix(strings.TrimPrefix(name, "https://"), "github.com/")
	if !repository.MatchString(name) {
		return nil, fmt.Errorf("on github, name must be like owner/repo, not %q", name)
	}
	lib := &library{latest: "HEAD", releases: map[string]release{"HEAD": {archive: tarball(name, "HEAD")}}, any: func(ref string) release {
		return release{archive: tarball(name, ref)}
	}, links: map[string]string{"Source": "https://github.com/" + name}}
	notes, err := releaseNotes(ctx, name)
	if err != nil { // the files are still there
		lib.links["Releases"] = "https://github.com/" + name + "/releases"
	}
	for _, n := range notes {
		lib.releases[n.Tag] = release{at: n.At, archive: tarball(name, n.Tag)}
	}
	lib.notes = notes
	return lib, nil
}

func tarball(repo, ref string) string {
	return githubArchives + "/" + repo + "/tar.gz/" + strings.ReplaceAll(url.PathEscape(ref), "%2F", "/")
}

type note struct {
	Tag  string `json:"tag_name"`
	Body string
	At   time.Time `json:"published_at"`
}

func releaseNotes(ctx context.Context, repo string) ([]note, error) {
	var notes []note
	err := fetchJSON(ctx, githubAPI+"/repos/"+repo+"/releases?per_page=100", &notes)
	return notes, err
}

var tagged = regexp.MustCompile(`^(.*?)[-@/_]?v?(\d+(?:\.\d+)*\S*)$`)

// notesBetween picks the release notes of a package between two versions, from
// a repository that may have releases of several.
func notesBetween(notes []note, name, since, version string) []note {
	short := strings.ToLower(path.Base(name))
	return slices.DeleteFunc(slices.Clone(notes), func(n note) bool {
		parts := tagged.FindStringSubmatch(n.Tag)
		if parts == nil || strings.TrimSpace(n.Body) == "" {
			return true
		}
		prefix := strings.ToLower(parts[1])
		if !slices.Contains([]string{"", "release", "rel", short, strings.ToLower(name)}, prefix) {
			return true
		}
		return compareVersions(parts[2], since) <= 0 || compareVersions(parts[2], version) > 0
	})
}

var onGitHub = regexp.MustCompile(`https://github\.com/[\w.-]+/[\w.-]+[\w-]`)

var githubPage = regexp.MustCompile(`^https?://(?:www\.)?github\.com/([\w.-]+/[\w.-]+?)(?:\.git)?(?:/(blob|raw|tree|issues|pull|releases)/?([^?#]*))?/?(?:\?[^#]*)?(?:#(.*))?$`)
var rawFile = regexp.MustCompile(`^https?://raw\.githubusercontent\.com/([\w.-]+/[\w.-]+)/([^?#]+)(?:\?[^#]*)?(?:#(.*))?$`)
var lineAnchor = regexp.MustCompile(`^L(\d+)`)

// Pages of github.com that aren't in a repository.
var notRepositories = []string{"features", "topics", "orgs", "sponsors", "marketplace", "search", "settings", "users", "collections", "about", "login", "apps", "enterprise", "solutions", "resources", "trending", "explore"}

// githubFile reads a file as it is in the repository. The page around it is
// ten times the size and shows it in pieces.
func (t *tools) githubFile(ctx context.Context, repo, where, anchor string) (*document, error) {
	where = strings.TrimPrefix(where, "refs/heads/")
	data, err := download(ctx, "https://raw.githubusercontent.com/"+repo+"/"+where)
	if errors.Is(err, errMissing) {
		unescaped, _ := url.PathUnescape(where)
		ref, file, _ := strings.Cut(unescaped, "/")
		pack, packErr := t.unpack(ctx, tarball(repo, ref), "")
		if packErr != nil {
			pack, packErr = t.unpack(ctx, tarball(repo, "HEAD"), "")
			ref = "HEAD"
		}
		if packErr != nil {
			return nil, fmt.Errorf("GitHub has no file %s in %s", file, repo)
		}
		return nil, fmt.Errorf("%s has no file %s at %s. Closest:\n%s", repo, file, ref, strings.Join(closestFiles(pack.files, file), "\n"))
	}
	if err != nil {
		return nil, err
	}
	doc := &document{Markdown: string(data)}
	if line := lineAnchor.FindStringSubmatch(anchor); line != nil {
		n, _ := strconv.Atoi(line[1])
		doc.start = lineOffset(doc.Markdown, n-10)
	}
	return doc, nil
}

func lineOffset(text string, line int) int {
	at := 0
	for l := range strings.Lines(text) {
		if line--; line <= 0 {
			break
		}
		at += len(l)
	}
	return at
}

// closestFiles are the ones with the same name, then with a similar path.
func closestFiles(files []file, wanted string) []string {
	var same, similar []string
	var paths []passage
	for _, f := range files {
		if strings.EqualFold(path.Base(f.path), path.Base(wanted)) {
			same = append(same, f.path)
		}
		paths = append(paths, passage{text: f.path})
	}
	for _, p := range rank(paths, strings.TrimSuffix(wanted, path.Ext(wanted)), 0) {
		if !slices.Contains(same, p.text) {
			similar = append(similar, p.text)
		}
	}
	all := append(same, similar...)
	return all[:min(len(all), 10)]
}

var errRefused = errors.New("GitHub can't answer that")

var errMissing = errors.New("it isn't there. Check the name")

func limited(resp *http.Response) error {
	until := ""
	if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		until = fmt.Sprintf(" Try again in %d minutes.", int(time.Until(time.Unix(reset, 0)).Minutes())+1)
	}
	return errors.New("GitHub limits how much it answers without a token, and that's used up." + until + " The user can set GITHUB_TOKEN on the server for more")
}
