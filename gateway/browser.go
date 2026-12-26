package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// browser is a Chromium that agents can use through the browse tool. Firecrawl
// Local has its own, but only lets it load pages. This one starts when it's
// first needed and stops a while after.
//
// It's controlled through a pipe that nothing else can open, and reaches the
// internet only through guard.
type browser struct {
	allowPrivate bool

	mu      sync.Mutex
	process *chromium
}

// chromium is a running one.
type chromium struct {
	commands io.WriteCloser
	stop     context.CancelFunc
	guard    net.Listener
	profile  string
	gone     chan struct{}

	mu      sync.Mutex
	last    int
	waiting map[int]chan reply
	events  map[string]func(method string, params json.RawMessage) // by session
}

type reply struct {
	Result json.RawMessage
	Error  *struct{ Message string }
}

// get returns the running browser, or starts it.
func (b *browser) get(ctx context.Context) (*chromium, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.process != nil {
		select {
		case <-b.process.gone:
			b.process = nil
		default:
			return b.process, nil
		}
	}
	process, err := startChromium(ctx, b.allowPrivate)
	if err != nil {
		return nil, fmt.Errorf("the browser didn't start: %w", err)
	}
	b.process = process
	return process, nil
}

func (b *browser) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.process != nil {
		b.process.stop()
		b.process = nil
	}
}

func startChromium(ctx context.Context, allowPrivate bool) (*chromium, error) {
	guard, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() { _ = http.Serve(guard, newGuard(allowPrivate)) }()
	profile, err := os.MkdirTemp("", "browse-")
	if err != nil {
		return nil, err
	}
	fromUs, commands, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	answers, toUs, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	args := []string{
		"--remote-debugging-pipe", "--user-data-dir=" + profile, "--window-size=1366,900",
		"--no-first-run", "--no-default-browser-check", "--disable-gpu", "--mute-audio", "--disable-notifications",
		"--disable-background-networking", "--disable-component-update", "--disable-sync", "--disable-extensions",
		// Everything goes through guard: loopback too, and no UDP or DNS around it.
		"--proxy-server=http://" + guard.Addr().String(), "--proxy-bypass-list=<-loopback>", "--disable-quic",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
	}
	for _, setting := range userAgent(ctx) {
		_, agent, _ := strings.Cut(setting, "=")
		args = append(args, "--user-agent="+agent)
	}
	life, stop := context.WithCancel(context.Background())
	cmd := exec.CommandContext(life, os.Getenv("FIRECRAWL_CHROME_PATH"), args...)
	cmd.ExtraFiles = []*os.File{fromUs, toUs} // 3 and 4, where Chromium expects them
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH")}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	said := &tail{}
	cmd.Stderr = said
	err = cmd.Start()
	_, _ = fromUs.Close(), toUs.Close()
	started := time.Now()
	c := &chromium{commands: commands, stop: stop, guard: guard, profile: profile, gone: make(chan struct{}),
		waiting: map[int]chan reply{}, events: map[string]func(string, json.RawMessage){}}
	if err != nil {
		stop()
		_, _, _ = commands.Close(), answers.Close(), guard.Close()
		_ = os.RemoveAll(profile)
		return nil, err
	}
	go func() {
		c.listen(answers)
		stopped := life.Err() != nil
		stop()
		_ = cmd.Wait()
		if !stopped {
			log.Printf("the browser for browse stopped after %s: %s", time.Since(started).Round(time.Second), said.text)
		}
		_, _, _ = commands.Close(), answers.Close(), guard.Close()
		_ = os.RemoveAll(profile)
		close(c.gone)
	}()
	return c, nil
}

// tail keeps the end of what is written to it.
type tail struct{ text []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.text = append(t.text, p...)
	t.text = t.text[max(0, len(t.text)-2000):]
	return len(p), nil
}

// listen passes on what Chromium says until it ends.
func (c *chromium) listen(answers io.Reader) {
	in := bufio.NewReader(answers)
	for {
		message, err := in.ReadBytes(0)
		if err != nil {
			return
		}
		var m struct {
			ID      int
			Method  string
			Params  json.RawMessage
			Session string `json:"sessionId"`
			reply
		}
		if json.Unmarshal(message[:len(message)-1], &m) != nil {
			continue
		}
		c.mu.Lock()
		waiting, handle := c.waiting[m.ID], c.events[m.Session]
		delete(c.waiting, m.ID)
		c.mu.Unlock()
		switch {
		case waiting != nil:
			waiting <- m.reply
		case m.Method != "" && handle != nil:
			handle(m.Method, m.Params)
		}
	}
}

var errBrowserGone = errors.New("the browser stopped, and its pages are gone. Open the page again")

// call runs a command of the DevTools protocol. session is empty for ones
// about the browser itself.
func (c *chromium) call(ctx context.Context, session, method string, params, result any) error {
	answer := make(chan reply, 1)
	c.mu.Lock()
	c.last++
	id := c.last
	c.waiting[id] = answer
	message, err := json.Marshal(struct {
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
		Session string `json:"sessionId,omitempty"`
	}{id, method, params, session})
	if err == nil {
		_, err = c.commands.Write(append(message, 0))
	}
	c.mu.Unlock()
	if err != nil {
		return errBrowserGone
	}
	select {
	case <-ctx.Done():
		return errTooSlow
	case <-c.gone:
		return errBrowserGone
	case r := <-answer:
		if r.Error != nil {
			return errors.New(r.Error.Message)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(r.Result, result)
	}
}

// newGuard is a proxy that connects to the public internet only, by the
// address a name really has at that moment. It does for this browser what
// Firecrawl Local does for its own, with the same rules.
func newGuard(allowPrivate bool) http.Handler {
	dialer := &net.Dialer{Timeout: 15 * time.Second, Control: func(_, target string, _ syscall.RawConn) error {
		at, err := netip.ParseAddrPort(target)
		if err != nil {
			return err
		}
		if !reachable(at.Addr(), allowPrivate) {
			return errPrivate
		}
		return nil
	}}
	transport := &http.Transport{DialContext: dialer.DialContext, MaxIdleConnsPerHost: 6, IdleConnTimeout: time.Minute}
	plain := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.Out.Host = r.In.Host },
		Transport: transport, FlushInterval: -1, ErrorLog: nil,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			message := "The site can't be reached."
			if errors.Is(err, errPrivate) {
				message = errPrivate.Error()
			}
			http.Error(w, message, http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			if r.URL.Scheme != "http" {
				http.Error(w, "", http.StatusBadRequest)
				return
			}
			plain.ServeHTTP(w, r)
			return
		}
		out, err := dialer.DialContext(r.Context(), "tcp", r.Host)
		if err != nil {
			http.Error(w, "", http.StatusBadGateway)
			return
		}
		defer out.Close()
		in, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer in.Close()
		if _, err := io.WriteString(in, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
			return
		}
		go func() {
			_, _ = io.Copy(out, buffered)
			_ = out.(*net.TCPConn).CloseWrite()
		}()
		_, _ = io.Copy(in, out)
	})
}

var errPrivate = errors.New("That address isn't on the public internet, and this server only opens ones that are")

var (
	never = []netip.Prefix{ // link-local and cloud metadata
		netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("100.100.100.200/32"), netip.MustParsePrefix("fe80::/10"),
	}
	notPublic = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("224.0.0.0/3"),
		netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fec0::/10"), netip.MustParsePrefix("ff00::/8"), netip.MustParsePrefix("2001:db8::/32"),
	}
	carriers = []netip.Prefix{netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("::/96")} // of an IPv4 address
)

func reachable(ip netip.Addr, allowPrivate bool) bool {
	ip = ip.Unmap().WithZone("")
	if ip == netip.IPv6Loopback() || ip == netip.IPv6Unspecified() {
		return allowPrivate
	}
	for _, carrier := range carriers {
		if carrier.Contains(ip) {
			whole := ip.As16()
			ip = netip.AddrFrom4([4]byte(whole[12:]))
		}
	}
	within := func(ranges []netip.Prefix) bool {
		for _, r := range ranges {
			if r.Contains(ip) {
				return true
			}
		}
		return false
	}
	return !within(never) && (allowPrivate || !within(notPublic))
}

// checkAddress refuses what the browser shouldn't open even before guard sees it.
func checkAddress(address string) error {
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("only http and https addresses can be opened, not %s", u.Scheme)
	}
	if u.User != nil {
		return errors.New("addresses with a password in them can't be opened")
	}
	return nil
}
