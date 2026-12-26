package main

import (
	"archive/zip"
	"bytes"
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
				{"body":"stale","created_at":"2026-01-04T00:00:00Z","author_association":"NONE","user":{"login":"stale[bot]"}},
				{"body":"thanks","created_at":"2026-01-05T00:00:00Z","author_association":"NONE","user":{"login":"d"}}]`)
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

func TestLoginsAreOnlyForTheirSites(t *testing.T) {
	cookies := parseCookies("# Netscape HTTP Cookie File\n\n#HttpOnly_.a.test\tTRUE\t/\tTRUE\t1900000000\tsession\tone\r\nb.test\tFALSE\t/app\tFALSE\t0\tid\ttwo\nnot a cookie\n")
	want := []params{
		{"domain": ".a.test", "path": "/", "secure": true, "name": "session", "value": "one", "httpOnly": true, "expires": 1.9e9},
		{"url": "http://b.test/app", "path": "/app", "secure": false, "name": "id", "value": "two", "httpOnly": false},
	}
	if fmt.Sprint(cookies) != fmt.Sprint(want) {
		t.Errorf("got  %v\nwant %v", cookies, want)
	}
}
