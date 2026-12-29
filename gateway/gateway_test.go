package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestReadingOnFromEachOffsetGivesTheWholePage(t *testing.T) {
	page := strings.Repeat("Zażółć gęślą jaźń 漢字 🙂 ", 40) + "\n" + strings.Repeat("A line.\n", 200) + strings.Repeat("é", 999)
	var whole strings.Builder
	for offset, reads := 0, 0; ; reads++ {
		part, next := clip(page, offset, 100)
		whole.WriteString(part)
		if next == 0 {
			break
		}
		if next <= offset || reads > len(page) {
			t.Fatalf("no progress at offset %d", offset)
		}
		offset = next
	}
	if whole.String() != page {
		t.Error("the parts don't add up to the page")
	}
}

func TestAddressesNoReaderNeedsAreLeftOut(t *testing.T) {
	for page, want := range map[string]string{
		"See [setup](https://a.test/setup) and [more](https://b.test/x)":  "See [setup](/setup) and [more](https://b.test/x)",
		"Fact[[9]](https://a.test/wiki/x_(y)#note-9) and [below](#below)": "Fact[9] and below",
		"## Usage[¶](#usage)": "## Usage",
		"[Other](https://a.test/other#part) [top](https://a.test/wiki/x_(y))":        "[Other](/other#part) [top](/wiki/x_(y))",
		`[![Logo](https://a.test/l.png "Us")](https://a.test/) ![](/dot.gif)[](/x).`: "[![Logo]](/) .",
		"`[a](#b)` and\n```md\n![x](y.png)\n\n\n\n[a](#b)\n```\n":                    "`[a](#b)` and\n```md\n![x](y.png)\n\n\n\n[a](#b)\n```\n",
		"[https://b.test](https://b.test/)":                                          "https://b.test/",
		"One\n\n \n\nTwo [elsewhere](https://a.test.evil.test/x)":                    "One\n\nTwo [elsewhere](https://a.test.evil.test/x)",
	} {
		if got := lighten(page, "https://a.test/wiki/x_(y)"); got != want {
			t.Errorf("%q became %q", page, got)
		}
	}
}

func TestOffsetsPointAtWhatTheyDescribe(t *testing.T) {
	page := "# One\ntext\n```sh\n# a comment\n```\n## Two\n" + strings.Repeat("ż", 400) + " needle here\n"
	got := headings(page, 1)
	if len(got) != 1 || !strings.HasPrefix(page[got[0].offset:], "## Two") {
		t.Errorf("headings after the first = %v, want only Two", got)
	}
	for _, p := range passages(0, page) {
		if !strings.HasPrefix(strings.TrimSpace(page[p.offset:]), p.text) {
			t.Errorf("offset %d isn't where %q starts", p.offset, p.text)
		}
	}
}

func TestSearchUnderstandsMoreThanExactText(t *testing.T) {
	filler := strings.Repeat("Some other text about servers.\n\n", 200)
	page := "# Guide\n" + filler + "## Deleting\nSet `maxRetries` to try again if a [folder](https://a.test/folders) is busy.\n\n" + filler
	name := func(int) string { return "https://a.test/" }
	for _, query := range []string{"MAXRETRIES", "how do I retry deleting folders", "if a folder is busy", "a.test/folders"} {
		found := format(search([]string{filler, page}, query), 2, name)
		if best, _, _ := strings.Cut(found, "Weaker matches"); !strings.Contains(best, "Guide > Deleting\nSet `maxRetries`") {
			t.Errorf("%s: got %q", query, found)
		}
	}
	if found := format(search([]string{page}, "zebra"), 2, name); found != "" {
		t.Errorf("found zebra in %q", found)
	}
	if found := format(search([]string{"網頁抓取工具\n\n完全不同"}, "抓取"), 2, name); !strings.Contains(found, "網頁抓取工具") {
		t.Errorf("Chinese: got %q", found)
	}
}

// The Dockerfile runs this with the model. Elsewhere, set GATEWAY_MODEL to its folder.
func TestSearchFindsTheSameThingInOtherWords(t *testing.T) {
	folder := os.Getenv("GATEWAY_MODEL")
	if folder == "" {
		t.Skip("GATEWAY_MODEL isn't set")
	}
	var err error
	if meaning, err = loadModel(folder); err != nil {
		t.Fatal(err)
	}
	defer func() { meaning = nil }()

	// From the original library, model2vec 0.13.0.
	text := "Set `maxRetries` to 3 — café Zażółć ß 網頁"
	want := []float32{0.04567, -0.02492, 0.01631}
	got := meaning.vector(text)[:3]
	if slices.ContainsFunc([]int{0, 1, 2}, func(i int) bool { return math.Abs(float64(got[i]-want[i])) > 1e-4 }) {
		t.Errorf("the vector starts with %v", got)
	}

	if found := search([]string{"완전히 다른 내용"}, "훅 제한 시간"); len(found) > 0 {
		t.Errorf("the English model guessed at Korean: %v", found)
	}

	page := strings.Repeat("Some other text about servers.\n\n", 200) + "## Images\nEncode the photo as base64.\n"
	name := func(int) string { return "" }
	if found := format(search([]string{page}, "send a picture"), 2, name); !strings.Contains(found, "Encode the photo") {
		t.Errorf("got %q", found)
	}
	if found := format(search([]string{page}, "zebra"), 2, name); found != "" {
		t.Errorf("found zebra in %q", found)
	}
}

func TestSearchShowsRepeatedTextOnce(t *testing.T) {
	text := "The limit is 100 requests for each batch, or 256 MB.\n"
	found := format(search([]string{text, "Beta. " + text}, "batch limit"), 2, func(page int) string { return fmt.Sprint("page ", page) })
	if strings.Count(found, "256 MB") != 1 {
		t.Errorf("got %q", found)
	}
}

func TestComposeFilesWrittenForOlderImagesStillWork(t *testing.T) {
	listen, engine, err := splitArgs([]string{"--host", "0.0.0.0", "--allowed-host", "myserver", "--port=4000"})
	want := []string{"serve", "--host", "127.0.0.1", "--port", "3003", "--allowed-host", "myserver"}
	if err != nil || listen != "0.0.0.0:4000" || !slices.Equal(engine, want) {
		t.Errorf("got %q %q %v", listen, engine, err)
	}
}

// fakeEngine answers like Firecrawl Local, with pages by URL.
func fakeEngine(t *testing.T, scrape func(options map[string]any) string) *httptest.Server {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"code":"UNAUTHORIZED"}`)
			return
		}
		if r.URL.Path == "/v2/scrape" {
			var options map[string]any
			_ = json.NewDecoder(r.Body).Decode(&options)
			fmt.Fprintf(w, `{"success":true,"data":%s}`, scrape(options))
		}
		if r.URL.Path == "/v2/map" {
			fmt.Fprint(w, `{"links":[{"url":"https://a.test/about"},{"url":"https://a.test/docs/permissions"},{"url":"https://de.a.test/permissions"}]}`)
		}
	}))
	t.Cleanup(engine.Close)
	return engine
}

type withToken string

func (token withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, engine *httptest.Server, token string) (*mcp.ClientSession, error) {
	address, _ := url.Parse(engine.URL)
	gateway := httptest.NewServer(newHandler(&supervisor{url: address}, false))
	t.Cleanup(gateway.Close)
	return mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: gateway.URL + "/mcp", HTTPClient: &http.Client{Transport: withToken(token)},
	}, nil)
}

func read(t *testing.T, session *mcp.ClientSession, arguments map[string]any) (string, bool) {
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "read_page", Arguments: arguments})
	if err != nil {
		t.Fatal(err)
	}
	return result.Content[0].(*mcp.TextContent).Text, result.IsError
}

func TestAgentsNeedTheToken(t *testing.T) {
	if _, err := connect(t, fakeEngine(t, nil), "wrong"); err == nil {
		t.Error("connected with a wrong token")
	}
}

// Tool definitions are in an agent's context whether or not it reads anything.
// The official server's take about 175,000 characters.
func TestToolDefinitionsStaySmall(t *testing.T) {
	session, err := connect(t, fakeEngine(t, nil), "secret")
	if err != nil {
		t.Fatal(err)
	}
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	definitions, _ := json.Marshal(listed.Tools)
	if size := len(definitions) + len(session.InitializeResult().Instructions); size > 6000 {
		t.Errorf("tool definitions and instructions take %d characters, more than 6,000", size)
	}
}

func TestReadingOnUsesTheSameCopyOfThePage(t *testing.T) {
	fetches := 0
	session, err := connect(t, fakeEngine(t, func(map[string]any) string {
		fetches++
		page, _ := json.Marshal(strings.Repeat(fmt.Sprintf("version %d\n", fetches), 5000))
		return fmt.Sprintf(`{"markdown":%s,"metadata":{"statusCode":200,"sourceURL":"https://a.test/"}}`, page)
	}), "secret")
	if err != nil {
		t.Fatal(err)
	}
	read(t, session, map[string]any{"url": "https://a.test/"})
	if more, _ := read(t, session, map[string]any{"url": "https://a.test/", "offset": 20000}); strings.Contains(more, "version 2") {
		t.Error("reading on fetched the page again")
	}
	if fresh, _ := read(t, session, map[string]any{"url": "https://a.test/"}); !strings.Contains(fresh, "version 2") {
		t.Error("a new read returned the old copy")
	}
}

func TestUnusablePagesAreErrors(t *testing.T) {
	pages := map[string]string{
		"https://a.test/missing": `{"markdown":"Not here","metadata":{"statusCode":404}}`,
		"https://a.test/blocked": `{"markdown":"Just a moment","blocked":true,"metadata":{"statusCode":200}}`,
		"https://a.test/empty":   `{"markdown":" ","metadata":{"statusCode":200}}`,
	}
	session, err := connect(t, fakeEngine(t, func(options map[string]any) string { return pages[options["url"].(string)] }), "secret")
	if err != nil {
		t.Fatal(err)
	}
	for page := range pages {
		if answer, isError := read(t, session, map[string]any{"url": page}); !isError {
			t.Errorf("%s was reported as readable: %s", page, answer)
		}
	}
}

// https://github.com/firecrawl/firecrawl/issues/5956
func TestSitesThatRefuseMarkdownAreAskedForHTML(t *testing.T) {
	session, err := connect(t, fakeEngine(t, func(options map[string]any) string {
		if options["headers"] == nil {
			return `{"markdown":"Not found","metadata":{"statusCode":404}}`
		}
		return `{"markdown":"Welcome","metadata":{"statusCode":200}}`
	}), "secret")
	if err != nil {
		t.Fatal(err)
	}
	if answer, isError := read(t, session, map[string]any{"url": "https://react.test/"}); isError || !strings.Contains(answer, "Welcome") {
		t.Errorf("got %q", answer)
	}
}

// Mapping one language of a documentation site shouldn't list every translation.
func TestMapKeepsToTheSection(t *testing.T) {
	urls := []string{"https://a.com/de/x", "https://a.com/en/x", "https://a.com/en/sub/y", "https://b.com/z"}
	for start, want := range map[string]string{
		"https://a.com/en/":    "2 URLs under https://a.com/en/ (and 2 elsewhere)\nhttps://a.com/en/x\nhttps://a.com/en/sub/y\n",
		"https://a.com/en":     "2 URLs under https://a.com/en/ (and 2 elsewhere)\nhttps://a.com/en/x\nhttps://a.com/en/sub/y\n",
		"https://a.com/en/x#1": "2 URLs under https://a.com/en/ (and 2 elsewhere)\nhttps://a.com/en/x\nhttps://a.com/en/sub/y\n",
		"https://a.com":        "3 URLs under https://a.com/ (and 1 elsewhere)\nhttps://a.com/de/x\nhttps://a.com/en/x\nhttps://a.com/en/sub/y\n",
		"https://c.com/":       "4 URLs\n" + strings.Join(urls, "\n") + "\n",
		"c.com":                "4 URLs\n" + strings.Join(urls, "\n") + "\n",
	} {
		if got := listURLs(start, urls); got != want {
			t.Errorf("%s: got %q", start, got)
		}
	}
}

func TestMissingPagesSuggestRealOnes(t *testing.T) {
	session, err := connect(t, fakeEngine(t, func(map[string]any) string {
		return `{"markdown":"Not here","metadata":{"statusCode":404}}`
	}), "secret")
	if err != nil {
		t.Fatal(err)
	}
	answer, isError := read(t, session, map[string]any{"url": "https://a.test/docs/configure-permissions"})
	if !isError || !strings.Contains(answer, "https://a.test/docs/permissions") || strings.Contains(answer, "/about") || strings.Contains(answer, "de.a.test") {
		t.Errorf("got %q", answer)
	}
}

func TestSiteSearchReadsEachPageOnce(t *testing.T) {
	site := siteIndex{
		urls:      []string{"https://a.test/de/setup", "https://a.test/en/setup", "https://a.test/zh-CN/setup", "https://a.test/en/use"},
		described: map[string]string{"https://a.test/en/use/": "Use"},
	}
	likely, known := likelyPages(site, "https://a.test/", "setup")
	if known != 2 || !slices.Equal(likely, []string{"https://a.test/en/setup", "https://a.test/en/use/"}) {
		t.Errorf("chose %v of %d", likely, known)
	}
}

func TestSiteSearchReadsTheLikeliestPage(t *testing.T) {
	var asked []any
	session, err := connect(t, fakeEngine(t, func(options map[string]any) string {
		if address := options["url"].(string); !strings.HasSuffix(address, "llms.txt") {
			asked = append(asked, address)
			return `{"markdown":"Permissions can be denied.","metadata":{"statusCode":200,"sourceURL":"` + address + `"}}`
		}
		return `{"markdown":"- [Access](https://a.test/docs/permissions.md): Who may do what","metadata":{"statusCode":200}}`
	}), "secret")
	if err != nil {
		t.Fatal(err)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "search_site", Arguments: map[string]any{
		"url": "https://a.test/", "find": "who has access: denied", "limit": 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	answer := result.Content[0].(*mcp.TextContent).Text
	if !slices.Equal(asked, []any{"https://a.test/docs/permissions"}) || !strings.Contains(answer, "can be denied") {
		t.Errorf("read %v, got %q", asked, answer)
	}
}

func TestSiteSearchStopsWhenTheSiteSaysItsTooMuch(t *testing.T) {
	var asked atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/map" {
			var links []string
			for i := range 30 {
				links = append(links, fmt.Sprintf(`{"url":"https://a.test/%d"}`, i))
			}
			fmt.Fprintf(w, `{"links":[%s]}`, strings.Join(links, ","))
			return
		}
		var options struct{ URL string }
		_ = json.NewDecoder(r.Body).Decode(&options)
		if r.URL.Path == "/v2/scrape" && !strings.HasSuffix(options.URL, "llms.txt") {
			asked.Add(1)
		}
		fmt.Fprint(w, `{"data":{"metadata":{"statusCode":429}}}`)
	}))
	defer site.Close()
	session, err := connect(t, site, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "search_site", Arguments: map[string]any{"url": "https://a.test/", "find": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if answer := result.Content[0].(*mcp.TextContent).Text; !result.IsError || asked.Load() != 5 || !strings.Contains(answer, "429") {
		t.Errorf("asked for %d pages, got %q", asked.Load(), answer)
	}
}

func TestBusySitesAreAskedOnceMore(t *testing.T) {
	patience = 0
	defer func() { patience = 5 * time.Second }()
	asked := 0
	session, err := connect(t, fakeEngine(t, func(map[string]any) string {
		if asked++; asked == 1 {
			return `{"markdown":"Too many requests","metadata":{"statusCode":429}}`
		}
		return `{"markdown":"Welcome","metadata":{"statusCode":200}}`
	}), "secret")
	if err != nil {
		t.Fatal(err)
	}
	if answer, isError := read(t, session, map[string]any{"url": "https://a.test/"}); isError || asked != 2 {
		t.Errorf("asked %d times, got %q", asked, answer)
	}
}

func TestPagesStillLoadingGetMoreTime(t *testing.T) {
	session, err := connect(t, fakeEngine(t, func(options map[string]any) string {
		if options["waitFor"] == nil {
			return `{"markdown":"Loading content...","metadata":{"statusCode":200}}`
		}
		return `{"markdown":"The content that took a while","metadata":{"statusCode":200}}`
	}), "secret")
	if err != nil {
		t.Fatal(err)
	}
	if answer, _ := read(t, session, map[string]any{"url": "https://a.test/"}); !strings.Contains(answer, "took a while") {
		t.Errorf("got %q", answer)
	}
}

func TestLibraryShowsWhatChangedBetweenVersions(t *testing.T) {
	releases := map[string]map[string]string{
		"/1.tgz": {
			"pkg-1/CHANGELOG.md":   "# Changes\n\n## 1.0\n\nFirst release.\n",
			"pkg-1/pkg/client.py":  "import os\n\n\nclass Client:\n    def get(self, url):\n        return self.send(url)\n\n    def stop(self):\n        pass\n",
			"pkg-1/tests/check.py": "assert True\n",
		},
		"/2.tgz": {
			"pkg-2/CHANGELOG.md":   "# Changes\n\n## 2.0\n\nAdded a time limit.\n\n## 1.0\n\nFirst release.\n",
			"pkg-2/pkg/client.py":  "import os\n\n\nclass Client:\n    def get(self, url, timeout=5):\n        return self.send(url)\n\n    def stop(self):\n        pass\n",
			"pkg-2/tests/check.py": "assert False\n",
		},
	}
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zipped := gzip.NewWriter(w)
		archive := tar.NewWriter(zipped)
		for name, content := range releases[r.URL.Path] {
			_ = archive.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))})
			_, _ = archive.Write([]byte(content))
		}
		_ = archive.Close()
		_ = zipped.Close()
	}))
	defer registry.Close()
	officialHosts = append(officialHosts, "127.0.0.1")
	reader := &tools{packages: newCache[*contents](3)}
	before, err := reader.unpack(t.Context(), registry.URL+"/1.tgz", "")
	if err != nil {
		t.Fatal(err)
	}
	after, err := reader.unpack(t.Context(), registry.URL+"/2.tgz", "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range changes(before.files, after.files) {
		got = append(got, fmt.Sprintf("%s [%s]\n%s", after.files[p.page].path, p.section, p.text))
	}
	want := []string{
		"CHANGELOG.md [Changes > 2.0]\nAdded a time limit.",
		"pkg/client.py [class Client:]\n  class Client:\n-     def get(self, url):\n+     def get(self, url, timeout=5):",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestLibraryVersions(t *testing.T) {
	lib := &library{latest: "2.10.0", releases: map[string]release{"1.9": {}, "2.0.0": {}, "2.0.1": {}, "2.10.0": {}, "2.11.0rc1": {}, "3.0.0-beta.1": {}}}
	for asked, want := range map[string]string{"2": "2.0.0", "2.0": "2.0.0", "2.0.1": "2.0.1", "2.5": "2.10.0", "1.9.0": "1.9", "3.0.0-beta.1": "3.0.0-beta.1", "9": ""} {
		if got, err := lib.closest(asked); got != want || (err != nil) != (want == "") {
			t.Errorf("%s means %q (%v), want %q", asked, got, err, want)
		}
	}
}

func TestEmptySections(t *testing.T) {
	page := "# Title\n## Syntax\ntext\n## Parent\n### Child\ntext\n## [Browser compatibility](https://a.example/#b)\n\n## See also\n- x\n"
	if got := emptySections(page); len(got) != 1 || got[0] != "Browser compatibility" {
		t.Errorf("got %q", got)
	}
}

func TestOtherDevicesNeedAToken(t *testing.T) {
	for _, test := range []struct {
		args  []string
		token string
		ok    bool
	}{
		{[]string{"--host", "0.0.0.0"}, "", false},
		{[]string{"--host=192.168.1.5"}, "", false},
		{[]string{"--host", "::"}, "", false},
		{[]string{"--host", "0.0.0.0", "--token="}, "", false},
		{[]string{"--host", "0.0.0.0", "--token", "secret"}, "", true},
		{[]string{"--host", "0.0.0.0"}, "secret", true},
		{nil, "", true},
		{[]string{"--host", "::1"}, "", true},
	} {
		t.Setenv("FIRECRAWL_LOCAL_TOKEN", test.token)
		listen, engine, err := splitArgs(test.args)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkToken(listen, engine); (err == nil) != test.ok {
			t.Errorf("%v with token %q: %v", test.args, test.token, err)
		}
	}
}

func TestSiteSearchFollowsLinksWithoutASitemap(t *testing.T) {
	d := &document{Markdown: "[a](/docs/library/index.html#top) [b](subprocess.html) ![p](x.png) [c](https://other.test/)"}
	d.Metadata.URL = "https://a.test/docs/"
	if got := d.links(); !slices.Equal(got, []string{"https://a.test/docs/library/index.html", "https://a.test/docs/subprocess.html"}) {
		t.Errorf("got %q", got)
	}
}
