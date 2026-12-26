package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func fakeGitHub(t *testing.T, answer http.HandlerFunc) *tools {
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	api, archives, hosts := githubAPI, githubArchives, officialHosts
	t.Cleanup(func() { githubAPI, githubArchives, officialHosts = api, archives, hosts })
	githubAPI, githubArchives, officialHosts = server.URL, server.URL, append(slices.Clone(hosts), "127.0.0.1")
	return &tools{packages: newCache[*contents](3)}
}

func TestIssuesShowHowTheProblemWasSolved(t *testing.T) {
	reader := fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("q")
		switch {
		case strings.HasSuffix(r.URL.Path, "/comments"):
			fmt.Fprint(w, `[
				{"body":"Same here","created_at":"2026-01-02T00:00:00Z","author_association":"NONE","user":{"login":"a"}},
				{"body":"+1","created_at":"2026-01-02T00:00:00Z","author_association":"NONE","user":{"login":"b"}},
				{"body":"any news?","created_at":"2026-01-02T00:00:00Z","author_association":"NONE","user":{"login":"c"}},
				{"body":"Fixed in 2.4.1. Please upgrade.","created_at":"2026-01-03T00:00:00Z","author_association":"MEMBER","user":{"login":"maintainer"}},
				{"body":"thanks","created_at":"2026-01-05T00:00:00Z","author_association":"NONE","user":{"login":"d"}},
				{"body":"stale","created_at":"2026-01-06T00:00:00Z","author_association":"NONE","user":{"login":"stale[bot]"}}]`)
		case strings.Contains(query, " OR ") && strings.Contains(query, "is:issue"):
			fmt.Fprint(w, `{"items":[
				{"number":1,"title":"Add dark mode","body":"Please","state":"open","html_url":"https://github.com/a/b/issues/1","created_at":"2026-01-01T00:00:00Z"},
				{"number":2,"title":"Crash on start","body":"<!-- fill in the template -->TypeError: Cannot read properties of undefined (reading 'socketPath')","state":"closed","state_reason":"completed",
				 "closed_at":"2026-01-03T00:00:00Z","html_url":"https://github.com/a/b/issues/2","comments":6}]}`)
		default: // nothing has every word of the message
			fmt.Fprint(w, `{"items":[]}`)
		}
	})
	result, err := reader.searchIssues(t.Context(), nil, issuesInput{Repo: "https://github.com/a/b", Find: "TypeError: Cannot read properties of undefined (reading 'socketPath') at /home/me/app.js:12"})
	if err != nil {
		t.Fatal(err)
	}
	got := result[0].(*mcp.TextContent).Text
	first, _, _ := strings.Cut(got, "\n")
	if first != "https://github.com/a/b/issues/2" || !strings.Contains(got, "closed 2026-01-03 as done") || !strings.Contains(got, "maintainer, maintainer, 2026-01-03:\nFixed in 2.4.1") {
		t.Errorf("the issue and its fix aren't first:\n%s", got)
	}
	for _, noise := range []string{"+1", "stale", "template"} {
		if strings.Contains(got, noise) {
			t.Errorf("%q is in the answer:\n%s", noise, got)
		}
	}
}

func TestSearchesForAnErrorLeaveOutWhatIsPersonal(t *testing.T) {
	for _, query := range issueQueries("Error: ENOENT /home/ada/secret/app.js at 0x7ffee4 on 2026-01-01T10:00") {
		if strings.Contains(query, "ada") || strings.Contains(query, "7ffee4") || strings.Contains(query, "2026") {
			t.Errorf("GitHub is asked for %q", query)
		}
	}
}

func TestReleaseNotesAreOfTheRightPackage(t *testing.T) {
	var notes []note
	for _, tag := range []string{"v3.0.0", "core@2.1.0", "other@2.1.0", "@scope/core@2.0.5", "v2.0.0", "nightly"} {
		notes = append(notes, note{Tag: tag, Body: "changes"})
	}
	var got []string
	for _, n := range notesBetween(notes, "@scope/core", "2.0.0", "2.9.9") {
		got = append(got, n.Tag)
	}
	if want := []string{"core@2.1.0", "@scope/core@2.0.5"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestLargeArchivesAreReadInParts(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	noise := make([]byte, 10<<20)
	_, _ = rand.Read(noise)
	for i, name := range []string{"pkg/native.so", "pkg/client.py", "pkg/more.so", "pkg/include/api.h"} {
		w, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			_, _ = w.Write(noise)
		} else {
			fmt.Fprintln(w, "def get(url): pass")
		}
	}
	_ = writer.Close()
	var sent atomic.Int64
	reader := fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		counted := &counter{ResponseWriter: w}
		http.ServeContent(counted, r, "pkg.whl", time.Time{}, bytes.NewReader(archive.Bytes()))
		if r.Header.Get("Range") != "" {
			sent.Add(int64(counted.sent))
		}
	})
	pack, err := reader.unpack(t.Context(), githubAPI+"/pkg.whl", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pack.files) != 1 || pack.files[0].path != "pkg/client.py" {
		t.Errorf("got %v", pack.files)
	}
	if n := sent.Load(); n == 0 || n > 3<<20 {
		t.Errorf("downloaded %d bytes of %d", n, archive.Len())
	}
}

type counter struct {
	http.ResponseWriter
	sent int
}

func (c *counter) Write(p []byte) (int, error) {
	c.sent += len(p)
	return c.ResponseWriter.Write(p)
}

func TestTheBrowserStaysOnThePublicInternet(t *testing.T) {
	for _, address := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.20.0.1", "100.100.1.1", "0.0.0.0", "::1", "::", "fd00::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "169.254.169.254"} {
		if reachable(netip.MustParseAddr(address), false) {
			t.Errorf("%s can be reached", address)
		}
	}
	for _, address := range []string{"169.254.169.254", "100.100.100.200", "fe80::1", "::ffff:169.254.169.254"} {
		if reachable(netip.MustParseAddr(address), true) {
			t.Errorf("%s can be reached when private addresses are allowed", address)
		}
	}
	for _, address := range []string{"1.1.1.1", "2606:4700::1111", "172.32.0.1"} {
		if !reachable(netip.MustParseAddr(address), false) {
			t.Errorf("%s can't be reached", address)
		}
	}

	// By name, both with and without encryption.
	private := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a private server was reached") }))
	defer private.Close()
	guard := httptest.NewServer(newGuard(false))
	defer guard.Close()
	through, _ := url.Parse(guard.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(through)}}
	port := private.Listener.Addr().String()[len("127.0.0.1"):]
	if _, err := client.Get("https://localhost" + port); err == nil {
		t.Error("the guard connected to localhost")
	}
	if resp, err := client.Get("http://localhost" + port); err == nil && resp.StatusCode != http.StatusBadGateway {
		t.Errorf("the guard answered HTTP %d for localhost", resp.StatusCode)
	}
}

func TestDownloadsOnlyFollowRedirectsToOfficialHosts(t *testing.T) {
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/secret" {
			t.Error("a redirect to another host was followed")
			return
		}
		_, port, _ := strings.Cut(r.Host, ":")
		http.Redirect(w, r, "http://localhost:"+port+"/secret", http.StatusFound)
	})
	if _, err := download(t.Context(), githubAPI+"/package"); err == nil {
		t.Error("the download worked")
	}
}

func TestLoginsAreOnlyForTheirSites(t *testing.T) {
	cookies := parseCookies("# Netscape HTTP Cookie File\n\n#HttpOnly_.a.test\tTRUE\t/\tTRUE\t1900000000\tsession\tone\r\nb.test\tFALSE\t/app\tFALSE\t0\tid\ttwo\nnot a cookie\n")
	want := []params{
		{"domain": ".a.test", "path": "/", "secure": true, "name": "session", "value": "one", "httpOnly": true, "sameSite": "Lax", "expires": 1.9e9},
		{"url": "http://b.test/app", "path": "/app", "secure": false, "name": "id", "value": "two", "httpOnly": false, "sameSite": "Lax"},
	}
	if fmt.Sprint(cookies) != fmt.Sprint(want) {
		t.Errorf("got  %v\nwant %v", cookies, want)
	}
	for address, names := range map[string][]string{
		"https://a.test/": {"session"}, "https://app.a.test/x": {"session"}, "http://b.test:8080/": {"id"},
		"https://evila.test/": nil, "https://a.test.evil.test/": nil, "https://evil.test/?a.test": nil,
	} {
		var got []string
		for _, c := range cookiesFor(address, slices.Clone(cookies)) {
			got = append(got, c["name"].(string))
		}
		if !slices.Equal(got, names) {
			t.Errorf("%s gets %v, not %v", address, got, names)
		}
	}
}

// A long thread is mostly people who have the same problem. Who solved it can
// be anyone.
func TestTelling(t *testing.T) {
	say := func(login, role, body string, up int) comment {
		c := comment{Body: body, Author: role}
		c.User.Login, c.Votes.Up = login, up
		return c
	}
	thread := []comment{
		say("stale[bot]", "NONE", "This was closed as resolved, because nothing happened. Reopen it if it isn't fixed.", 0),
		say("ann", "NONE", "Same problem here, any fix or workaround for this?\n```\nError: socket hang up\n    at connResetException (node:internal/errors:720:14)\n```", 12),
		say("max", "MEMBER", "Can you share a small repository that shows it?", 0),
		say("bob", "NONE", "Setting `keepAliveTimeout: 0` on the agent made it go away for me:\n```js\nnew Agent({ keepAliveTimeout: 0 })\n```", 87),
		say("cat", "NONE", "> Setting keepAliveTimeout fixed it, that's the solution and workaround\n\nThat didn't work for me.", 0),
		say("dan", "NONE", "+1", 0),
		say("max", "MEMBER", "Root cause found: the pool reuses a socket that the server has closed. Fixed by #4120, which is released in 7.2.1.", 30),
		say("eve", "NONE", "Thanks!", 1),
		say("fay", "NONE", "I still get this in 7.2.0, when will it be released?", 2),
	}
	var who []string
	for _, c := range telling(thread) {
		who = append(who, c.User.Login)
	}
	if len(who) != 3 || who[0] != "bob" && who[1] != "bob" || !slices.Contains(who, "max") {
		t.Errorf("picked %v", who)
	}
	if got := telling(thread); !strings.Contains(got[len(got)-1].Body, "7.2.1") && !strings.Contains(got[len(got)-2].Body, "7.2.1") {
		t.Errorf("the maintainer's answer is missing")
	}
}

func TestReadingALibraryFromStartToFinish(t *testing.T) {
	pack := func(files map[string]string) []byte {
		var out bytes.Buffer
		zipped := gzip.NewWriter(&out)
		archive := tar.NewWriter(zipped)
		for name, content := range files {
			_ = archive.WriteHeader(&tar.Header{Name: "b-1/" + name, Size: int64(len(content)), Mode: 0o644})
			_, _ = archive.Write([]byte(content))
		}
		archive.Close()
		zipped.Close()
		return out.Bytes()
	}
	client := "class Client {\n  // Sends one request.\n  send(request) {}\n%s}\n"
	reader := fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/b/tar.gz/v1.0.0":
			_, _ = w.Write(pack(map[string]string{"README.md": "# B\n\nA client.", "src/client.js": fmt.Sprintf(client, "")}))
		case "/a/b/tar.gz/v2.0.0", "/a/b/tar.gz/HEAD":
			_, _ = w.Write(pack(map[string]string{"README.md": "# B\n\nA client.", "src/client.js": fmt.Sprintf(client, "  retryBudget = 3;\n")}))
		case "/repos/a/b/releases":
			fmt.Fprint(w, `[{"tag_name":"v2.0.0","body":"Adds a retry budget","published_at":"2026-12-01T00:00:00Z"},{"tag_name":"v1.0.0","body":"First","published_at":"2026-01-01T00:00:00Z"}]`)
		default:
			http.NotFound(w, r)
		}
	})
	for _, test := range []struct {
		ask     libraryInput
		want    []string
		without string
	}{
		{libraryInput{}, []string{"A client.", "src/client.js"}, ""},
		{libraryInput{Find: "retryBudget"}, []string{"src/client.js", "retryBudget = 3"}, "A client."},
		{libraryInput{File: "src/client.js", Version: "v1.0.0"}, []string{"send(request)"}, "retryBudget"},
		{libraryInput{File: "src"}, []string{"client.js"}, "README"},
		{libraryInput{Since: "v1.0.0", Version: "v2.0.0"}, []string{"Adds a retry budget", "+   retryBudget = 3"}, ""},
	} {
		test.ask.Registry, test.ask.Name = "github", "a/b"
		result, err := reader.readLibrary(t.Context(), nil, test.ask)
		if err != nil {
			t.Errorf("%+v: %v", test.ask, err)
			continue
		}
		got := result[0].(*mcp.TextContent).Text
		for _, want := range test.want {
			if !strings.Contains(got, want) {
				t.Errorf("%+v: %q is missing in\n%s", test.ask, want, got)
			}
		}
		if test.without != "" && strings.Contains(got, test.without) {
			t.Errorf("%+v: %q is in\n%s", test.ask, test.without, got)
		}
	}
	if _, err := reader.readLibrary(t.Context(), nil, libraryInput{Registry: "github", Name: "a/b", File: "src/cleint.js"}); err == nil || !strings.Contains(err.Error(), "src/client.js") {
		t.Errorf("a wrong file name gives %v", err)
	}
}
