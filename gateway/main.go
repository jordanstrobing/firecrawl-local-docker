// Command gateway is the container's entry point. It runs Firecrawl Local on a
// loopback port and puts an MCP server for agents, at /mcp, in front of it. Every
// other request goes through to Firecrawl Local's own API unchanged.
//
// It holds no token and makes no access decisions: Firecrawl Local checks the
// token and Host of every request, including the ones to /mcp.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	engineBinary = "firecrawl-local"
	engineAddr   = "127.0.0.1:3003"
)

func main() {
	log.SetFlags(0)
	args := os.Args[1:]
	if len(args) == 0 || args[0] != "serve" {
		// Any other command, such as `docker run IMAGE scrape URL`, is Firecrawl Local's.
		path, err := exec.LookPath(engineBinary)
		if err != nil {
			log.Fatal(err)
		}
		log.Fatal(syscall.Exec(path, append([]string{engineBinary}, args...), os.Environ()))
	}
	if err := serve(args[1:]); err != nil {
		log.Fatal(err)
	}
}

// serve runs until the container is told to stop or Firecrawl Local exits, in
// which case it returns an error so that Docker restarts the container.
func serve(args []string) error {
	listen, engineArgs, err := splitArgs(args)
	if err != nil {
		return err
	}
	if folder := os.Getenv("GATEWAY_MODEL"); folder != "" {
		if meaning, err = loadModel(folder); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	engine := &supervisor{url: &url.URL{Scheme: "http", Host: engineAddr}, args: engineArgs}
	server := &http.Server{
		Addr:              listen,
		Handler:           newHandler(engine, cloudSearch()),
		ReadHeaderTimeout: 10 * time.Second,
	}
	failed := make(chan error, 1)
	go func() {
		failed <- server.ListenAndServe()
		stop()
	}()
	log.Printf("MCP server for agents on http://%s/mcp", listen)

	if err := engine.run(ctx); err != nil {
		return err
	}
	select {
	case err := <-failed: // the server ended ctx, not a signal
		return err
	default:
		return nil
	}
}

// splitArgs takes --host and --port, which are the gateway's, out of the
// arguments for `firecrawl-local serve`, and points the engine at loopback.
func splitArgs(args []string) (listen string, engine []string, err error) {
	host, port := "127.0.0.1", "3002"
	engineHost, enginePort, _ := net.SplitHostPort(engineAddr)
	engine = []string{"serve", "--host", engineHost, "--port", enginePort}
	for i := 0; i < len(args); i++ {
		flag, value, inline := strings.Cut(args[i], "=")
		if flag != "--host" && flag != "--port" && flag != "-p" {
			engine = append(engine, args[i])
			continue
		}
		if !inline {
			if i++; i == len(args) {
				return "", nil, errors.New(flag + " needs a value")
			}
			value = args[i]
		}
		if flag == "--host" {
			host = value
		} else {
			port = value
		}
	}
	return net.JoinHostPort(host, port), engine, nil
}

// cloudSearch reports whether the owner lets searches go to Firecrawl Cloud.
func cloudSearch() bool {
	mode := os.Getenv("FIRECRAWL_CLOUD")
	return mode == "search" || mode == "auto"
}

func newHandler(engine *supervisor, search bool) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/mcp", requireAccess(engine.url, mcpHandler(engine, search)))
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(engine.url)
			r.Out.Host = r.In.Host // the engine checks it
		},
	}
	mux.Handle("/", proxy)
	mux.Handle("POST /v2/scrape", healing(engine, proxy))
	return mux
}

// healing restarts an engine that says in its answer that it lost its browser,
// so that the API's next caller gets a working one.
func healing(engine *supervisor, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generation := engine.current()
		answer := &recorder{ResponseWriter: w}
		next.ServeHTTP(answer, r)
		var result struct {
			Error string
			Data  struct{ Warning string }
		}
		if json.Unmarshal(answer.body.Bytes(), &result) == nil && lostBrowser(result.Error+result.Data.Warning) {
			engine.restart(generation, "it lost its browser")
		}
	})
}

// recorder keeps a copy of the response body.
type recorder struct {
	http.ResponseWriter
	body bytes.Buffer
}

func (r *recorder) Write(p []byte) (int, error) {
	r.body.Write(p)
	return r.ResponseWriter.Write(p)
}

// requireAccess lets a request through only if Firecrawl Local would: it asks
// for /health with the caller's own Host and token, and passes on any refusal.
func requireAccess(engine *url.URL, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		check, err := http.NewRequestWithContext(r.Context(), http.MethodGet, engine.JoinPath("health").String(), nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		check.Host = r.Host
		check.Header.Set("Authorization", r.Header.Get("Authorization"))
		resp, err := http.DefaultClient.Do(check)
		if err != nil {
			http.Error(w, "Firecrawl Local isn't answering", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
			return
		}
		next.ServeHTTP(w, r)
	})
}
