package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"time"
)

// fetchJSON decodes an API's answer. The results after the first may
// not fit it.
func fetchJSON(ctx context.Context, address string, result any, optional ...any) error {
	data, err := download(ctx, address)
	if err != nil {
		return err
	}
	for _, other := range optional {
		_ = json.Unmarshal(data, other)
	}
	return json.Unmarshal(data, result)
}

// officialHosts are the only places the gateway itself connects to, whatever an
// answer or a redirect says. Pages go through Firecrawl Local.
var officialHosts = []string{"registry.npmjs.org", "pypi.org", "files.pythonhosted.org", "crates.io", "static.crates.io", "proxy.golang.org", "storage.googleapis.com",
	"api.github.com", "codeload.github.com", "raw.githubusercontent.com", "api.stackexchange.com", "publish.x.com", mavenCentral, mavenMirror, "rubygems.org"}

// Maven Central refuses networks that download a lot, and asks them not to
// retry: https://central.sonatype.org/faq/429-error/. Google's copy has the
// same files, about a day later.
const (
	mavenCentral = "repo1.maven.org"
	mavenMirror  = "maven-central.storage-download.googleapis.com"
)

var mavenRefused atomic.Int64 // when it last did, in Unix seconds

var officialClient = &http.Client{CheckRedirect: func(req *http.Request, before []*http.Request) error {
	if len(before) > 5 {
		return errors.New("the registry redirects too often")
	}
	if !slices.Contains(officialHosts, req.URL.Hostname()) {
		return fmt.Errorf("%s isn't one of the hosts to read from", req.URL.Hostname())
	}
	return nil
}}

func download(ctx context.Context, address string) ([]byte, error) {
	resp, err := request(ctx, address, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArchive+1))
	if len(data) > maxArchive {
		return nil, errTooLarge
	}
	return data, err
}

var errTooLarge = fmt.Errorf("they're larger than %d MB. Try read_page or search_site on its documentation", maxArchive>>20)

// request asks for a file, or only some of its bytes.
func request(ctx context.Context, address, part string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(officialHosts, req.URL.Hostname()) {
		return nil, fmt.Errorf("%s isn't one of the hosts to read from", req.URL.Hostname())
	}
	if req.URL.Host == mavenCentral && time.Now().Unix()-mavenRefused.Load() < 3600 {
		req.URL.Host, req.Host = mavenMirror, mavenMirror
	}
	req.Header.Set("User-Agent", "firecrawl-local-docker (+https://github.com/jordanstrobing/firecrawl-local-docker)") // crates.io asks for one
	if req.URL.Hostname() == "api.github.com" && githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+githubToken)
	}
	if part != "" {
		req.Header.Set("Range", part)
	}
	resp, err := officialClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errTooSlow
		}
		return nil, err
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		return resp, nil
	}
	defer resp.Body.Close()
	if req.URL.Host == mavenCentral && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden) {
		mavenRefused.Store(time.Now().Unix())
		return request(ctx, address, part)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, errMissing
	case resp.Header.Get("X-RateLimit-Remaining") == "0":
		return nil, limited(resp)
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("%s limits how much it answers, and that's used up for now", req.URL.Host)
	case resp.StatusCode == http.StatusUnprocessableEntity:
		return nil, errRefused
	}
	return nil, fmt.Errorf("%s answered HTTP %d", req.URL.Host, resp.StatusCode)
}
