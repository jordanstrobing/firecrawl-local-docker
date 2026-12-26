package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed browse.js
var browseScript string

const (
	maxTabs   = 8
	tabTime   = 10 * time.Minute // without use
	stepTime  = 15 * time.Second
	stepsTime = 40 * time.Second // for all steps of a call
	settled   = 500 * time.Millisecond
)

type browseInput struct {
	Page   string   `json:"page" jsonschema:"the address to open, or the ID of a page that's open, to go on with it"`
	Do     []string `json:"do,omitempty" jsonschema:"steps in order, by the number or name of what to use: click 12, click Load more until some text, fill 7 some text, select 9 Newest, press Enter, scroll until some text, back, wait 5, look (a picture), accept (say OK to what the next step asks)"`
	Find   string   `json:"find,omitempty" jsonschema:"only the parts about this"`
	Offset int      `json:"offset,omitempty" jsonschema:"where to continue in a long page"`
}

// tab is a page that an agent uses.
type tab struct {
	browser *chromium
	context string // keeps its cookies apart from other tabs'

	mu      sync.Mutex // one call at a time
	used    time.Time
	session string
	target  string
	seen    []string // the lines the agent has
	typed   bool     // since the page last settled

	state   sync.Mutex
	loading map[string]string // the hosts of requests, by ID
	quiet   time.Time         // since when there are none
	status  int               // of the page
	failed  string            // why the page didn't load
	main    string            // the request for the page
	told    int               // how many of these the agent knows
	missing []string          // hosts that scripts or data couldn't be loaded from
	asked   []string          // by the page, in dialogs
	accept  bool              // the next one
	opened  string            // a new tab that the page opened
	files   []string          // that it wanted to download
}

type tabs struct {
	browser browser
	mu      sync.Mutex
	open    map[string]*tab
	first   *cache[[]string] // the lines of pages as they were when they opened, by address
}

func newTabs() *tabs {
	allowed := slices.Contains(os.Args, "--allow-private") || slices.Contains([]string{"1", "true"}, os.Getenv("FIRECRAWL_LOCAL_ALLOW_PRIVATE"))
	return &tabs{browser: browser{allowPrivate: allowed}, open: map[string]*tab{}, first: newCache[[]string](50)}
}

// closeUnused ends tabs that nobody uses any more, and the browser after the last.
func (t *tabs) closeUnused() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, page := range t.open {
		if page.mu.TryLock() {
			if time.Since(page.used) > tabTime {
				t.drop(id)
			}
			page.mu.Unlock()
		}
	}
	if len(t.open) == 0 {
		t.browser.close()
	} else {
		time.AfterFunc(time.Minute, t.closeUnused)
	}
}

// drop needs t.mu.
func (t *tabs) drop(id string) {
	page := t.open[id]
	delete(t.open, id)
	if page.context == "" {
		return // it never opened
	}
	page.browser.mu.Lock()
	delete(page.browser.events, page.session)
	page.browser.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = page.browser.call(ctx, "", "Target.disposeBrowserContext", params{"browserContextId": page.context}, nil)
	}()
}

type params map[string]any

// new opens a tab, locked for the caller.
func (t *tabs) new(ctx context.Context, address string) (string, *tab, error) {
	id := strings.ToLower(rand.Text()[:10])
	page := &tab{loading: map[string]string{}, used: time.Now()}
	page.mu.Lock() // for the caller, so that it isn't closed before it's used
	for !t.add(id, page) {
		select {
		case <-ctx.Done():
			return "", nil, errors.New("all pages are being used by other agents. Try again in a moment")
		case <-time.After(200 * time.Millisecond):
		}
	}
	err := t.start(ctx, page)
	if err == nil {
		err = page.open(ctx, address)
	}
	if err != nil {
		t.mu.Lock()
		t.drop(id)
		t.mu.Unlock()
		return "", nil, err
	}
	return id, page, nil
}

func (t *tabs) start(ctx context.Context, page *tab) error {
	chromium, err := t.browser.get(ctx)
	if err != nil {
		return err
	}
	page.browser = chromium
	var made struct {
		Context string `json:"browserContextId"`
	}
	if err := chromium.call(ctx, "", "Target.createBrowserContext", params{"disposeOnDetach": true}, &made); err != nil {
		return err
	}
	page.context = made.Context
	_ = chromium.call(ctx, "", "Browser.setDownloadBehavior", params{"behavior": "deny", "browserContextId": page.context, "eventsEnabled": false}, nil)
	var target struct {
		ID string `json:"targetId"`
	}
	if err := chromium.call(ctx, "", "Target.createTarget", params{"url": "about:blank", "browserContextId": page.context}, &target); err != nil {
		return err
	}
	return page.attach(ctx, target.ID)
}

// add makes room by closing the page that wasn't used for longest. It returns
// false if all are being used at this moment.
func (t *tabs) add(id string, page *tab) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.open) >= maxTabs {
		oldest := ""
		for id, other := range t.open {
			if !other.mu.TryLock() {
				continue
			}
			if oldest == "" || other.used.Before(t.open[oldest].used) {
				oldest = id
			}
			other.mu.Unlock()
		}
		if oldest == "" {
			return false
		}
		t.drop(oldest)
	}
	if len(t.open) == 0 {
		time.AfterFunc(time.Minute, t.closeUnused)
	}
	t.open[id] = page
	return true
}

// attach starts listening to and controlling a target.
func (p *tab) attach(ctx context.Context, target string) error {
	var attached struct {
		Session string `json:"sessionId"`
	}
	if err := p.browser.call(ctx, "", "Target.attachToTarget", params{"targetId": target, "flatten": true}, &attached); err != nil {
		return err
	}
	p.browser.mu.Lock()
	delete(p.browser.events, p.session)
	p.session, p.target = attached.Session, target
	p.browser.events[attached.Session] = func(method string, data json.RawMessage) { p.event(attached.Session, method, data) }
	p.browser.mu.Unlock()
	for _, method := range []string{"Page.enable", "Network.enable"} {
		if err := p.call(ctx, method, nil, nil); err != nil {
			return err
		}
	}
	return p.call(ctx, "Emulation.setFocusEmulationEnabled", params{"enabled": true}, nil)
}

func (p *tab) call(ctx context.Context, method string, params, result any) error {
	return p.browser.call(ctx, p.session, method, params, result)
}

func (p *tab) event(session, method string, data json.RawMessage) {
	var e struct {
		Request  string `json:"requestId"`
		Type     string
		Loader   string `json:"loaderId"`
		Frame    string `json:"frameId"`
		Message  string
		URL      string
		Error    string `json:"errorText"`
		Response struct{ Status int }
		Sent     struct{ URL string } `json:"request"`
		Canceled bool
		Name     string `json:"suggestedFilename"`
	}
	_ = json.Unmarshal(data, &e)
	p.state.Lock()
	defer p.state.Unlock()
	switch method {
	case "Network.requestWillBeSent":
		if e.Type == "Document" && e.Frame == p.target {
			p.main, p.status, p.failed = e.Request, 0, ""
			p.missing, p.told = nil, 0
			clear(p.loading)
		}
		// These stay open, and would look like the page is never done.
		if e.Type != "EventSource" && e.Type != "WebSocket" && e.Type != "Ping" && e.Type != "Media" {
			host := ""
			if u, err := url.Parse(e.Sent.URL); err == nil {
				host = u.Hostname()
			}
			p.loading[e.Request] = host
		}
	case "Network.responseReceived":
		if e.Request == p.main {
			p.status = e.Response.Status
		}
	case "Network.loadingFailed", "Network.loadingFinished":
		if e.Request == p.main && method == "Network.loadingFailed" {
			p.failed = e.Error
		} else if host := p.loading[e.Request]; e.Error != "" && !e.Canceled && e.Error != "net::ERR_ABORTED" &&
			slices.Contains([]string{"Script", "Fetch", "XHR"}, e.Type) && !slices.Contains(p.missing, host) {
			p.missing = append(p.missing, host)
		}
		delete(p.loading, e.Request)
		if len(p.loading) == 0 {
			p.quiet = time.Now()
		}
	case "Page.javascriptDialogOpening":
		answer := "Cancel"
		if p.accept || e.Type == "alert" || e.Type == "beforeunload" {
			answer = "OK"
		}
		p.accept = false
		p.asked = append(p.asked, fmt.Sprintf("The page said %q. The answer was %s.", e.Message, answer))
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = p.browser.call(ctx, session, "Page.handleJavaScriptDialog", params{"accept": answer == "OK"}, nil)
		}()
	case "Page.windowOpen":
		p.opened = e.URL
	case "Page.downloadWillBegin":
		p.files = append(p.files, e.URL)
	}
}

// settle waits until the page has loaded and stopped changing.
func (p *tab) settle(ctx context.Context) {
	p.typed = false
	deadline := time.Now().Add(stepTime)
	start := time.Now()
	for time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(100 * time.Millisecond)
		p.state.Lock()
		waiting, quiet := len(p.loading) > 0, time.Since(p.quiet)
		p.state.Unlock()
		// A request that never ends, or an animation, shouldn't take all of the time.
		patient := time.Since(start) < stepTime/2
		if waiting && patient || quiet < settled || time.Since(start) < settled {
			continue
		}
		var still float64
		if err := p.run(ctx, "quiet", nil, &still); err != nil {
			continue
		}
		if time.Duration(still)*time.Millisecond >= settled || !patient {
			return
		}
	}
}

// run calls a function of browse.js in the page.
func (p *tab) run(ctx context.Context, function string, args []any, result any) error {
	var world struct {
		ID int `json:"executionContextId"`
	}
	// The same world as before, unless the page is a new one.
	if err := p.call(ctx, "Page.createIsolatedWorld", params{"frameId": p.target, "worldName": "browse"}, &world); err != nil {
		return err
	}
	input, err := json.Marshal(args)
	if err != nil {
		return err
	}
	if args == nil {
		input = []byte("[]")
	}
	var answer struct {
		Result    struct{ Value json.RawMessage }
		Exception *struct {
			Text  string
			Error struct{ Description string } `json:"exception"`
		} `json:"exceptionDetails"`
	}
	expression := "globalThis.browse || " + browseScript + ";\nbrowse." + function + "(..." + string(input) + ")"
	if err := p.call(ctx, "Runtime.evaluate", params{"expression": expression, "contextId": world.ID, "returnByValue": true, "userGesture": true}, &answer); err != nil {
		return err
	}
	if answer.Exception != nil {
		message, _, _ := strings.Cut(answer.Exception.Error.Description, "\n")
		return errors.New(strings.TrimPrefix(message, "Error: "))
	}
	if result == nil || answer.Result.Value == nil {
		return nil
	}
	return json.Unmarshal(answer.Result.Value, result)
}

func (p *tab) open(ctx context.Context, address string) error {
	if err := checkAddress(address); err != nil {
		return err
	}
	if saved := cookiesFor(address, parseCookies(string(readLogins()))); len(saved) > 0 {
		if err := p.browser.call(ctx, "", "Storage.setCookies", params{"cookies": saved, "browserContextId": p.context}, nil); err != nil {
			log.Printf("the logins can't be used: %v", err)
		}
	}
	var result struct {
		Error string `json:"errorText"`
	}
	if err := p.call(ctx, "Page.navigate", params{"url": address}, &result); err != nil {
		return err
	}
	if result.Error == "net::ERR_TUNNEL_CONNECTION_FAILED" {
		return fmt.Errorf("%s can't be reached, or isn't on the public internet", address)
	}
	if result.Error != "" && result.Error != "net::ERR_ABORTED" {
		return fmt.Errorf("%s doesn't open: %s", address, result.Error)
	}
	p.settle(ctx)
	var declined bool
	if err := p.run(ctx, "decline", nil, &declined); err == nil && declined {
		p.settle(ctx)
		p.state.Lock()
		p.asked = append(p.asked, "The page asked about cookies. The optional ones were declined.")
		p.state.Unlock()
	}
	return nil
}

var until = regexp.MustCompile(`(?i)^\s*((?:click|scroll|press)\b.*?) until (.+)$`)

var keys = map[string]int{"Enter": 13, "Tab": 9, "Escape": 27, "Backspace": 8, "Delete": 46, "ArrowUp": 38, "ArrowDown": 40,
	"ArrowLeft": 37, "ArrowRight": 39, "PageUp": 33, "PageDown": 34, "Home": 36, "End": 35, "Space": 32}

const maxRepeats = 30

// repeat does a step until the page shows some text.
func (p *tab) repeat(ctx context.Context, step, wanted string) error {
	last := ""
	for n := range maxRepeats + 1 {
		var now struct{ Lines []string }
		if err := p.run(ctx, "read", nil, &now); err != nil {
			return err
		}
		all := strings.Join(now.Lines, "\n")
		if strings.Contains(strings.ToLower(all), strings.ToLower(wanted)) {
			return nil
		}
		if n > 0 && all == last {
			return fmt.Errorf("%q isn't there, and nothing changes any more after %d", wanted, n)
		}
		last = all
		if n == maxRepeats || ctx.Err() != nil {
			break
		}
		if _, err := p.step(ctx, step); err != nil {
			return fmt.Errorf("%q isn't there after %d times: %w", wanted, n, err)
		}
	}
	return fmt.Errorf("%q isn't there yet. Do it again to go on", wanted)
}

// step does one thing on the page. It returns a picture if that was asked for.
func (p *tab) step(ctx context.Context, step string) ([]byte, error) {
	verb, rest, _ := strings.Cut(strings.TrimSpace(step), " ")
	if !strings.EqualFold(verb, "accept") {
		defer func() { // it was only for this step
			p.state.Lock()
			p.accept = false
			p.state.Unlock()
		}()
	}
	rest = strings.TrimSpace(rest)
	what, value, _ := strings.Cut(rest, " ")
	field, quoted := []any{what, value, false}, false
	if strings.HasPrefix(rest, `"`) { // fill "First name" Ada
		if name, after, ok := strings.Cut(rest[1:], `"`); ok {
			field = []any{name, strings.TrimSpace(after), true}
			if strings.EqualFold(verb, "click") {
				rest, quoted = name, true
			}
		}
	}
	if m := until.FindStringSubmatch(step); m != nil {
		return nil, p.repeat(ctx, m[1], strings.Trim(m[2], `"`))
	}
	switch strings.ToLower(verb) {
	case "click":
		var at *struct {
			X, Y float64
			File bool
		}
		if err := p.run(ctx, "point", []any{rest, quoted}, &at); err != nil {
			return nil, err
		}
		if at != nil && at.File {
			return nil, errors.New("files can't be uploaded")
		}
		if at != nil {
			for _, kind := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
				event := params{"type": kind, "x": at.X, "y": at.Y}
				if kind != "mouseMoved" {
					event["button"], event["clickCount"] = "left", 1
				}
				if err := p.call(ctx, "Input.dispatchMouseEvent", event, nil); err != nil {
					return nil, err
				}
			}
		}
	case "fill", "type":
		var typed *string
		if err := p.run(ctx, "focus", field, &typed); err != nil {
			return nil, err
		}
		if typed != nil {
			err := p.press(ctx, "Backspace") // what was there is selected
			if *typed != "" && err == nil {
				err = p.call(ctx, "Input.insertText", params{"text": *typed}, nil)
			}
			if err != nil {
				return nil, err
			}
		}
	case "select":
		var wanted *string
		if err := p.run(ctx, "select", field, &wanted); err != nil {
			return nil, err
		}
		if wanted != nil {
			if err := p.choose(ctx, *wanted); err != nil {
				return nil, err
			}
		}
	case "press":
		if err := p.press(ctx, rest); err != nil {
			return nil, err
		}
	case "scroll":
		for range 40 {
			var end bool
			if err := p.run(ctx, "scroll", nil, &end); err != nil || end {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
	case "back":
		var history struct {
			Current int `json:"currentIndex"`
			Entries []struct{ ID int }
		}
		if err := p.call(ctx, "Page.getNavigationHistory", nil, &history); err != nil {
			return nil, err
		}
		if history.Current < 2 { // the first is about:blank
			return nil, errors.New("there's no page to go back to")
		}
		if err := p.call(ctx, "Page.navigateToHistoryEntry", params{"entryId": history.Entries[history.Current-1].ID}, nil); err != nil {
			return nil, err
		}
	case "wait":
		seconds, err := strconv.Atoi(strings.TrimSuffix(rest, "s"))
		if err != nil || seconds < 1 || seconds > 20 {
			return nil, errors.New("wait takes 1 to 20 seconds")
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(seconds) * time.Second):
		}
	case "accept":
		p.state.Lock()
		p.accept = true
		p.state.Unlock()
		return nil, nil
	case "look":
		var picture struct{ Data []byte }
		err := p.call(ctx, "Page.captureScreenshot", params{"format": "png"}, &picture)
		return picture.Data, err
	default:
		return nil, errors.New("a step starts with click, fill, select, press, scroll, back, wait, look or accept")
	}
	if verb := strings.ToLower(verb); verb == "fill" || verb == "type" {
		p.typed = true // what follows will wait
		return nil, nil
	}
	p.settle(ctx)
	return nil, p.follow(ctx)
}

// choose opens a list that the page made itself and picks from it, after typing
// what it looks for if that's not shown yet.
func (p *tab) choose(ctx context.Context, wanted string) error {
	if _, err := p.step(ctx, "click 0"); err != nil {
		return err
	}
	var choices *string
	if err := p.run(ctx, "choice", []any{wanted}, &choices); err != nil {
		return err
	}
	if choices != nil {
		if err := p.call(ctx, "Input.insertText", params{"text": wanted}, nil); err != nil {
			return err
		}
		p.settle(ctx)
		had := *choices
		if choices = nil; p.run(ctx, "choice", []any{wanted}, &choices) != nil || choices != nil {
			return fmt.Errorf("it has no choice %q, only %s", wanted, shorten(had, 1000))
		}
	}
	if _, err := p.step(ctx, "click 0"); err != nil {
		return err
	}
	// A list to choose several things from stays open, over the page.
	if choices = nil; p.run(ctx, "choice", []any{wanted}, &choices) == nil && choices == nil {
		_ = p.press(ctx, "Escape")
		p.settle(ctx)
	}
	return nil
}

func (p *tab) press(ctx context.Context, key string) error {
	code, ok := keys[key]
	if !ok {
		return fmt.Errorf("press takes Enter, Tab, Escape, Backspace, Delete, Space, Home, End, PageUp, PageDown or ArrowUp, ArrowDown, ArrowLeft and ArrowRight, not %q", key)
	}
	event := params{"key": key, "code": key, "windowsVirtualKeyCode": code}
	switch key {
	case "Enter":
		event["text"] = "\r"
	case "Space":
		event["key"], event["text"] = " ", " "
	}
	for _, kind := range []string{"keyDown", "keyUp"} {
		event["type"] = kind
		if err := p.call(ctx, "Input.dispatchKeyEvent", event, nil); err != nil {
			return err
		}
	}
	return nil
}

// follow goes on in the new tab if the page opened one.
func (p *tab) follow(ctx context.Context) error {
	p.state.Lock()
	opened := p.opened
	p.opened = ""
	p.state.Unlock()
	if opened == "" {
		return nil
	}
	var all struct {
		Targets []struct {
			ID     string `json:"targetId"`
			Type   string
			Opener string `json:"openerId"`
		} `json:"targetInfos"`
	}
	if err := p.browser.call(ctx, "", "Target.getTargets", nil, &all); err != nil {
		return err
	}
	for _, target := range all.Targets {
		if target.Opener == p.target && target.Type == "page" {
			if err := p.attach(ctx, target.ID); err != nil {
				return err
			}
			p.seen = nil
			p.settle(ctx)
			return nil
		}
	}
	return nil
}

var (
	byNumber = regexp.MustCompile(`(?i)^\s*(?:click|fill|type|select) (\d+)\b`)
	numbered = regexp.MustCompile(`\[(\d+)[ :][^\]]*\]`)
)

// unknown returns the first of the steps with a number that isn't the same as
// when an agent last opened this address. Agents often give the address again
// instead of the ID.
func (t *tabs) unknown(ctx context.Context, page *tab, address string, steps []string) string {
	var now struct{ Lines []string }
	if page.run(ctx, "read", nil, &now) != nil {
		return ""
	}
	before, _ := t.first.get(address)
	t.first.put(address, now.Lines)
	label := func(lines []string, n string) string {
		for _, m := range numbered.FindAllStringSubmatch(strings.Join(lines, "\n"), -1) {
			if m[1] == n {
				return m[0]
			}
		}
		return ""
	}
	for _, step := range steps {
		if m := byNumber.FindStringSubmatch(step); m != nil {
			if is := label(now.Lines, m[1]); is == "" || is != label(before, m[1]) {
				return step
			}
		}
	}
	return ""
}

func (t *tools) browse(ctx context.Context, _ *engine, in browseInput) ([]mcp.Content, error) {
	start := time.Now()
	id := strings.TrimSpace(in.Page)
	opening := strings.ContainsAny(id, ".:/")
	t.tabs.mu.Lock()
	page := t.tabs.open[id]
	t.tabs.mu.Unlock()
	switch {
	case opening:
		err := checkAddress(address(in.Page))
		if err == nil {
			id, page, err = t.tabs.new(ctx, address(in.Page))
		}
		if err != nil {
			return nil, err
		}
	case page == nil:
		return nil, fmt.Errorf("there's no open page %q. Pages close after %d minutes without use, or to make room for others. Give the address to open it again", in.Page, int(tabTime.Minutes()))
	}
	if !opening {
		page.mu.Lock()
	}
	defer page.mu.Unlock()
	page.used = time.Now()

	var pictures []mcp.Content
	problem := ""
	if opening {
		if step := t.tabs.unknown(ctx, page, address(in.Page), in.Do); step != "" {
			problem = fmt.Sprintf("Nothing was done, because the number in %q isn't known to be the right one. The numbers are below. Give the page's ID to use them.", step)
			in.Do = nil
		}
	}
	steps, cancel := context.WithTimeout(ctx, max(time.Second, stepsTime-time.Since(start)))
	defer cancel()
	for i, step := range in.Do {
		picture, err := page.step(steps, step)
		if errors.Is(err, errBrowserGone) {
			return nil, err
		}
		if steps.Err() != nil && ctx.Err() == nil {
			err = errors.New("the time for one call is up. Go on from here in the next one")
		}
		if err != nil {
			problem = fmt.Sprintf("Step %d, %q, didn't work: %v.", i+1, step, err)
			if left := len(in.Do) - i - 1; left > 0 {
				problem += fmt.Sprintf(" Steps left untried: %d.", left)
			}
			break
		}
		if picture != nil {
			pictures = append(pictures, &mcp.ImageContent{Data: picture, MIMEType: "image/png"})
		}
	}
	answer, err := page.report(ctx, id, in, problem)
	if err != nil {
		return nil, err
	}
	return append(text(answer), pictures...), nil
}

// report says what the page looks like now, or only what is new if the agent
// has most of it already.
func (p *tab) report(ctx context.Context, id string, in browseInput, problem string) (string, error) {
	if p.typed {
		p.settle(ctx)
	}
	var now struct {
		Title, URL string
		Lines      []string
	}
	if err := p.run(ctx, "read", nil, &now); err != nil {
		return "", err
	}
	var b strings.Builder
	if problem != "" {
		b.WriteString(problem + "\n\n")
	}
	p.state.Lock()
	for _, said := range p.asked {
		b.WriteString(said + "\n")
	}
	for _, file := range p.files {
		fmt.Fprintf(&b, "The page offered a file. Read it with read_page if it's a document: %s\n", file)
	}
	if p.told < len(p.missing) {
		fmt.Fprintf(&b, "Parts of the page may be missing or not work, because scripts or data couldn't be loaded from %s.\n", strings.Join(p.missing[p.told:], ", "))
	}
	p.asked, p.files, p.told = nil, nil, len(p.missing)
	status := p.status
	p.state.Unlock()
	fmt.Fprintf(&b, "page %s: %s\n%s\n", id, now.Title, now.URL)
	if status >= 400 {
		fmt.Fprintf(&b, "The site answered HTTP %d (%s).\n", status, http.StatusText(status))
	}
	b.WriteString("\n")

	before := map[string]int{}
	for _, line := range p.seen {
		before[line]++
	}
	var added []string
	for _, line := range now.Lines {
		if before[line]--; before[line] < 0 {
			added = append(added, line)
		}
	}
	had := len(p.seen) > 0
	gone := len(p.seen) + len(added) - len(now.Lines)
	p.seen = now.Lines

	whole := strings.Join(now.Lines, "\n")
	shown := strings.Join(added, "\n")
	switch {
	case in.Find != "":
		found := format(search([]string{whole}, in.Find), 1, func(int) string { return "" })
		if found == "" {
			found = fmt.Sprintf("Nothing on the page matches %q.", in.Find)
		}
		b.WriteString(strings.TrimSpace(found))
	case had && in.Offset == 0 && len(in.Do) > 0 && len(shown) < len(whole)*2/3:
		if len(added) == 0 && gone == 0 {
			b.WriteString("Nothing on the page changed.")
			break
		}
		fmt.Fprintf(&b, "Only this is new. The rest of the page is as before, without %d lines that are gone. For the whole page, call this with only its ID.\n\n", gone)
		part, next := clip(shown, 0, pageChars)
		b.WriteString(part)
		if next > 0 {
			b.WriteString("\n\n[There's more.]")
		}
	default:
		part, next := clip(whole, in.Offset, pageChars)
		b.WriteString(part)
		b.WriteString(more(whole, next))
		if strings.TrimSpace(whole) == "" {
			b.WriteString("The page shows no text. Use look to see it.")
		}
	}
	return b.String(), nil
}

// loginsFile holds cookies in the format of cookies.txt, which browser
// extensions export. Only the owner can put it there.
var loginsFile = os.Getenv("BROWSE_COOKIES")

// readLogins returns the file, which can change while the server runs.
func readLogins() []byte {
	if loginsFile == "" {
		return nil
	}
	data, err := os.ReadFile(loginsFile)
	if err != nil {
		log.Printf("the logins can't be used: %v", err)
	}
	return data
}

// signedIn names the sites that the owner lets agents use an account on.
func signedIn() string {
	var sites []string
	for line := range strings.Lines(string(readLogins())) {
		if fields := strings.Split(strings.TrimPrefix(line, "#HttpOnly_"), "\t"); len(fields) == 7 && !strings.HasPrefix(line, "# ") {
			sites = append(sites, strings.TrimPrefix(fields[0], "."))
		}
	}
	slices.Sort(sites)
	return strings.Join(slices.Compact(sites), ", ")
}

func parseCookies(text string) []params {
	var cookies []params
	for line := range strings.Lines(text) {
		line, httpOnly := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "#HttpOnly_")
		fields := strings.Split(line, "\t")
		if len(fields) != 7 || strings.HasPrefix(line, "#") {
			continue
		}
		cookie := params{"domain": fields[0], "path": fields[2], "secure": fields[3] == "TRUE", "name": fields[5], "value": fields[6], "httpOnly": httpOnly, "sameSite": "Lax"}
		if fields[1] != "TRUE" { // for this host only
			delete(cookie, "domain")
			scheme := "http"
			if fields[3] == "TRUE" {
				scheme = "https"
			}
			cookie["url"] = scheme + "://" + strings.TrimPrefix(fields[0], ".") + fields[2]
		}
		if expires, err := strconv.ParseFloat(fields[4], 64); err == nil && expires > 0 {
			cookie["expires"] = expires
		}
		cookies = append(cookies, cookie)
	}
	return cookies
}

// cookiesFor keeps the cookies of the site that an agent asks for. Without this
// and SameSite, any other page could use the account, with a form that sends itself.
func cookiesFor(address string, cookies []params) []params {
	asked, err := url.Parse(address)
	if err != nil {
		return nil
	}
	within := func(host, domain string) bool { return host == domain || strings.HasSuffix(host, "."+domain) }
	return slices.DeleteFunc(cookies, func(c params) bool {
		domain, _ := c["domain"].(string)
		if domain == "" {
			u, err := url.Parse(c["url"].(string))
			if err != nil {
				return true
			}
			domain = u.Hostname()
		}
		domain = strings.ToLower(strings.TrimPrefix(domain, "."))
		host := strings.ToLower(asked.Hostname())
		return !within(host, domain) && !within(domain, host)
	})
}
