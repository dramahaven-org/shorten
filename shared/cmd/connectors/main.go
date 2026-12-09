// Command connectors serves the active read-only catalogue connectors behind a
// single public port.
//
// By default this gateway starts the active binaries on loopback and routes by
// path prefix. A provider may instead run independently when its
// <PROVIDER>_UPSTREAM_URL is set to an HTTP(S) origin:
//
//	GET /dramabox/v1/dramas      -> 127.0.0.1:8080 /v1/dramas
//	GET /reelshort/v1/dramas     -> 127.0.0.1:8082 /v1/dramas
//	GET /goodshort/v1/dramas     -> 127.0.0.1:8083 /v1/dramas
//	GET /dramawave/v1/dramas     -> 127.0.0.1:8081 /v1/dramas (opt-in)
//	GET /healthz                 -> gateway and locally supervised children
//	GET /providers/healthz       -> aggregate provider status
//
// The child binaries are the real connectors: they keep their own catalogue
// connections, the CONNECTOR_TOKEN gate and their request logging unchanged.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// provider describes one connector child process and its public prefix.
type provider struct {
	name   string // public prefix and log label
	binary string // executable name next to this binary
	addr   string // loopback listen address
	dsnEnv string // env var holding this provider's read-only DSN
	wrEnv  string // env var holding an optional writer DSN
}

// childProcess keeps the wait result observable while the gateway coordinates
// graceful shutdown. Calling Wait in exactly one goroutine also reaps children
// that exit during a rolling deploy.
type childProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

var providers = []provider{
	{name: "dramabox", binary: "dbx-api", addr: "127.0.0.1:8080", dsnEnv: "DRAMABOX_DATABASE_URL", wrEnv: "DRAMABOX_WRITER_DATABASE_URL"},
	{name: "reelshort", binary: "rs-api", addr: "127.0.0.1:8082", dsnEnv: "REELSHORT_DATABASE_URL", wrEnv: "REELSHORT_WRITER_DATABASE_URL"},
	{name: "goodshort", binary: "gs-api", addr: "127.0.0.1:8083", dsnEnv: "GOODSHORT_DATABASE_URL", wrEnv: "GOODSHORT_WRITER_DATABASE_URL"},
}

func activeProviders() []provider {
	active := append([]provider(nil), providers...)
	if strings.EqualFold(strings.TrimSpace(os.Getenv("DRAMAWAVE_ENABLED")), "true") {
		active = append(active, provider{name: "dramawave", binary: "dw-api", addr: "127.0.0.1:8081", dsnEnv: "DRAMAWAVE_DATABASE_URL"})
	}
	// NetShort needs an account JWT for anything beyond the free prefix, so it
	// stays opt-in until the operator supplies NS_TOKEN.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("NETSHORT_ENABLED")), "true") {
		active = append(active, provider{name: "netshort", binary: "ns-api", addr: "127.0.0.1:8085", dsnEnv: "NETSHORT_DATABASE_URL"})
	}

	// FlickReels needs a member JWT for the catalogue at all, so it is opt-in
	// for the same reason as NetShort.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("FLICKREELS_ENABLED")), "true") {
		active = append(active, provider{name: "flickreels", binary: "ff-api", addr: "127.0.0.1:8086", dsnEnv: "FLICKREELS_DATABASE_URL"})
	}

	// ShortMax needs no credentials, but its catalogue is seeded by an importer,
	// so it stays opt-in until that import has run on the host.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SHORTTV_ENABLED")), "true") {
		active = append(active, provider{name: "shorttv", binary: "sm-api", addr: "127.0.0.1:8087", dsnEnv: "SHORTTV_DATABASE_URL"})
	}

	// MoboReels needs no credentials either; its catalogue is seeded the same way.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MOBOREELS_ENABLED")), "true") {
		active = append(active, provider{name: "moboreels", binary: "mb-api", addr: "127.0.0.1:8088", dsnEnv: "MOBOREELS_DATABASE_URL"})
	}

	// DramaNova is credential-free like MoboReels; its catalogue is seeded by dnimport.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("DRAMANOVA_ENABLED")), "true") {
		active = append(active, provider{name: "dramanova", binary: "dn-api", addr: "127.0.0.1:8089", dsnEnv: "DRAMANOVA_DATABASE_URL"})
	}

	// Vigloo is credential-free as well; vgimport seeds its catalogue.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("VIGLOO_ENABLED")), "true") {
		active = append(active, provider{name: "vigloo", binary: "vg-api", addr: "127.0.0.1:8090", dsnEnv: "VIGLOO_DATABASE_URL"})
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("VIBESHORT_ENABLED")), "true") {
		active = append(active, provider{name: "vibeshort", binary: "vs-api", addr: "127.0.0.1:8091", dsnEnv: "VIBESHORT_DATABASE_URL"})
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("JOYREELS_ENABLED")), "true") {
		active = append(active, provider{name: "joyreels", binary: "jr-api", addr: "127.0.0.1:8092", dsnEnv: "JOYREELS_DATABASE_URL"})
	}
	return active
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	port := envOr("PORT", "10000")
	active := activeProviders()
	targets, local, err := providerTargets(active)
	if err != nil {
		log.Error("invalid provider configuration", "err", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var children []*childProcess
	for _, p := range local {
		cmd, err := startChild(p, log)
		if err != nil {
			log.Error("start connector", "provider", p.name, "err", err)
			shutdownChildren(children, log)
			os.Exit(1)
		}
		child := &childProcess{cmd: cmd, done: make(chan struct{})}
		children = append(children, child)
		go func(c *childProcess) {
			err := c.cmd.Wait()
			close(c.done)
			if err != nil {
				log.Error("connector exited", "cmd", c.cmd.Args[0], "err", err)
			} else {
				log.Error("connector exited", "cmd", c.cmd.Args[0])
			}
			stop()
		}(child)
	}
	defer shutdownChildren(children, log)

	for _, p := range local {
		if err := waitForAddr(ctx, p.addr, 90*time.Second); err != nil {
			log.Error("connector did not open its port", "provider", p.name, "addr", p.addr, "err", err)
			shutdownChildren(children, log)
			os.Exit(1)
		}
	}

	localTargets := make(map[string]*url.URL, len(local))
	for _, p := range local {
		localTargets[p.name] = targets[p.name]
	}
	mux := routesWithHealth(targets, localTargets, log)

	srv := &http.Server{
		Addr:              "0.0.0.0:" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		<-ctx.Done()
		// Give child processes time to flush requests and close their pools after
		// the public listener drains.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	var prefixes []string
	for _, p := range active {
		prefixes = append(prefixes, "/"+p.name)
	}
	log.Info("connectors gateway listening", "addr", srv.Addr, "prefixes", strings.Join(prefixes, " "))
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error("serve", "err", err)
		shutdownChildren(children, log)
		os.Exit(1)
	}
}

// providerTargets permits migrating one provider at a time without changing
// the externally visible paths. An external provider is supervised separately;
// it must not prevent this gateway or other providers from starting.
func providerTargets(active []provider) (map[string]*url.URL, []provider, error) {
	targets := make(map[string]*url.URL, len(active))
	var local []provider
	for _, p := range active {
		key := strings.ToUpper(p.name) + "_UPSTREAM_URL"
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			targets[p.name] = &url.URL{Scheme: "http", Host: p.addr}
			local = append(local, p)
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, nil, fmt.Errorf("%s must be an HTTP(S) origin without credentials, path, query or fragment", key)
		}
		u.Path = ""
		targets[p.name] = u
	}
	return targets, local, nil
}

// startChild launches one connector with its own catalogue and listen address.
func startChild(p provider, log *slog.Logger) (*exec.Cmd, error) {
	dsn := strings.TrimSpace(os.Getenv(p.dsnEnv))
	if dsn == "" {
		return nil, fmt.Errorf("%s is not set", p.dsnEnv)
	}
	bin := p.binary
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(filepath.Dir(exe), bin)

	cmd := exec.Command(path, "-addr", p.addr)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(),
		"DATABASE_URL="+dsn,
		"ADDR="+p.addr,
	)
	// Discovery writes use the configured writer database; an empty value keeps
	// the connector read-only.
	if wr := strings.TrimSpace(os.Getenv(p.wrEnv)); wr != "" {
		cmd.Env = append(cmd.Env, "CATALOG_WRITER_DATABASE_URL="+wr)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	log.Info("connector started", "provider", p.name, "pid", cmd.Process.Pid, "addr", p.addr)
	return cmd, nil
}

// shutdownChildren first lets connectors finish in-flight requests and close
// their database pools, then force-kills only children that exceed the grace
// period. This fits inside the Compose health/shutdown window while avoiding abrupt
// termination on ordinary deploys.
func shutdownChildren(children []*childProcess, log *slog.Logger) {
	if len(children) == 0 {
		return
	}
	pending := make([]bool, len(children))
	remaining := 0
	for i, child := range children {
		select {
		case <-child.done:
			continue
		default:
		}
		pending[i] = true
		remaining++
		if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			log.Warn("signal connector for shutdown", "cmd", child.cmd.Args[0], "err", err)
		}
	}
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for remaining > 0 {
		for i, child := range children {
			if !pending[i] {
				continue
			}
			select {
			case <-child.done:
				pending[i] = false
				remaining--
			default:
			}
		}
		if remaining == 0 {
			return
		}
		select {
		case <-deadline.C:
			for i, child := range children {
				if pending[i] {
					log.Warn("force-killing connector after shutdown timeout", "cmd", child.cmd.Args[0])
					_ = child.cmd.Process.Kill()
				}
			}
			return
		case <-ticker.C:
		}
	}
}

// waitForAddr blocks until the connector accepts connections or the deadline
// passes. A cold database connection plus Go runtime start can take a few seconds.
func waitForAddr(ctx context.Context, addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err == nil {
			conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// routes builds the multiplexer. Exported as a function so tests can point it
// at stub upstreams instead of real child processes.
func routes(targets map[string]*url.URL, log *slog.Logger) http.Handler {
	return routesWithHealth(targets, targets, log)
}

func routesWithHealth(targets, required map[string]*url.URL, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	for name, target := range targets {
		proxy := httputil.NewSingleHostReverseProxy(target)
		proxy.ErrorLog = nil
		prefix := "/" + name
		// ServeMux would 307 a bare "/name" to "/name/"; answer 404 instead so
		// the prefix never leaks a redirect.
		mux.HandleFunc(prefix, func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
		mux.Handle(prefix+"/", http.StripPrefix(prefix, proxy))
	}
	// Container liveness depends only on children it supervises. Diagnostics
	// still expose the aggregate state of every routed provider.
	mux.HandleFunc("/healthz", healthHandler(required, log))
	mux.HandleFunc("/providers/healthz", healthHandler(targets, log))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
	})
	return mux
}

// healthHandler reports 200 only when every connector answers, so a platform
// health check reflects the whole unit.
func healthHandler(targets map[string]*url.URL, log *slog.Logger) http.HandlerFunc {
	client := &http.Client{Timeout: 5 * time.Second}
	return func(w http.ResponseWriter, r *http.Request) {
		type result struct {
			Status string `json:"status"`
			Error  string `json:"error,omitempty"`
		}
		out := map[string]result{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		ok := true
		for name, target := range targets {
			wg.Add(1)
			go func(name string, target *url.URL) {
				defer wg.Done()
				resp, err := client.Get(target.String() + "/healthz")
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					out[name] = result{Status: "error", Error: err.Error()}
					ok = false
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					out[name] = result{Status: "error", Error: resp.Status}
					ok = false
					return
				}
				out[name] = result{Status: "ok"}
			}(name, target)
		}
		wg.Wait()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		code := http.StatusOK
		if !ok {
			code = http.StatusServiceUnavailable
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[bool]string{true: "ok", false: "degraded"}[ok], "connectors": out})
	}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
