package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// supervisor runs Firecrawl Local and restarts it when it is stuck in a way it
// can't recover from, which Docker can't tell from outside:
//   - Once it loses its connection to Chromium, it renders no more pages, while
//     /health stays ok: https://github.com/firecrawl/firecrawl/issues/6389
//   - Under load it can stop answering altogether without exiting:
//     https://github.com/firecrawl/firecrawl/issues/6250
type supervisor struct {
	url  *url.URL
	args []string

	mu         sync.Mutex
	generation int // counts starts, so that several callers restart it only once
	end        context.CancelFunc
}

// run keeps the engine running until ctx ends. If the engine exits by itself,
// run returns an error, and Docker restarts the container.
func (s *supervisor) run(ctx context.Context) error {
	go s.watch(ctx)
	for {
		engineCtx, end := context.WithCancel(ctx)
		s.mu.Lock()
		s.generation++
		s.end = end
		s.mu.Unlock()

		cmd := exec.CommandContext(engineCtx, engineBinary, s.args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Env = append(userAgent(ctx), os.Environ()...) // the owner's own setting wins
		cmd.Env = slices.DeleteFunc(cmd.Env, func(v string) bool { return strings.HasPrefix(v, "GITHUB_TOKEN=") })
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		// SIGTERM lets it close Chromium. Docker kills the container after 10 seconds.
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 5 * time.Second
		err := cmd.Run()
		asked := engineCtx.Err() != nil
		end()
		if cmd.Process != nil {
			cleanUp(cmd.Process.Pid)
		}
		if ctx.Err() != nil {
			return nil
		}
		if !asked {
			return errors.Join(errors.New("firecrawl-local stopped"), err)
		}
	}
}

var chromiumVersion = regexp.MustCompile(`\d+(\.\d+){3}`)

// userAgent makes Firecrawl Local describe its browser as it is, with the name
// Firecrawl Local always gives. By default it says that it's Chrome 141 on a
// Mac, which sites can tell isn't true, and that is a reason to block it.
func userAgent(ctx context.Context) []string {
	browser, err := exec.CommandContext(ctx, os.Getenv("FIRECRAWL_CHROME_PATH"), "--version").Output()
	version := chromiumVersion.Find(browser)
	if err != nil || version == nil {
		return nil
	}
	engine, err := exec.CommandContext(ctx, engineBinary, "--version").Output()
	fields := strings.Fields(string(engine))
	if err != nil || len(fields) == 0 {
		return nil
	}
	major, _, _ := strings.Cut(string(version), ".")
	machine := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	return []string{fmt.Sprintf("FIRECRAWL_LOCAL_USER_AGENT=Mozilla/5.0 (X11; Linux %s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s.0.0.0 Safari/537.36 FirecrawlLocal/%s (+https://firecrawl.dev/local)",
		machine, major, fields[len(fields)-1])}
}

// cleanUp removes what an engine that didn't end cleanly leaves behind: its
// Chromium processes and their profile.
func cleanUp(group int) {
	_ = syscall.Kill(-group, syscall.SIGKILL)
	profiles, _ := filepath.Glob(filepath.Join(os.TempDir(), "firecrawl-local-chrome-*"))
	for _, profile := range profiles {
		_ = os.RemoveAll(profile)
	}
}

func (s *supervisor) current() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

// restart ends the engine, unless it was already restarted since generation.
func (s *supervisor) restart(generation int, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation == generation && s.end != nil {
		log.Printf("restarting firecrawl-local: %s", reason)
		s.end()
	}
}

// ready waits until an engine newer than generation answers.
func (s *supervisor) ready(ctx context.Context, generation int) error {
	for s.current() <= generation || !s.answers(ctx, time.Second) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// answers reports whether the engine answers at all. Without a token that is a
// 401, which is enough.
func (s *supervisor) answers(ctx context.Context, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url.JoinPath("health").String(), nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close() == nil
}

func (s *supervisor) watch(ctx context.Context) {
	missed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Second):
		}
		generation := s.current()
		if s.answers(ctx, 10*time.Second) {
			missed = 0
		} else if missed++; missed == 3 {
			s.restart(generation, "it stopped answering")
			missed = 0
		}
	}
}

// lostBrowser recognizes the engine's message, in an error or a page's
// warning, for a browser it can no longer use.
func lostBrowser(message string) bool {
	return strings.Contains(message, "could not open a tab")
}
