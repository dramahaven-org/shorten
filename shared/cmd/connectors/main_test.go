package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func upstream(t *testing.T, body string, health string) *url.URL {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(health))
			return
		}
		_, _ = w.Write([]byte(body + " path=" + r.URL.Path + " raw=" + r.URL.RawQuery))
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestPrefixRoutesStripAndForward(t *testing.T) {
	targets := map[string]*url.URL{
		"dramabox":  upstream(t, "dramabox", `{"status":"ok"}`),
		"reelshort": upstream(t, "reelshort", `{"status":"ok"}`),
	}
	h := routes(targets, quiet())

	for name := range targets {
		req := httptest.NewRequest(http.MethodGet, "/"+name+"/v1/dramas?limit=2&sort=views_desc", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", name, rec.Code)
		}
		want := name + " path=/v1/dramas raw=limit=2&sort=views_desc"
		if got := rec.Body.String(); got != want {
			t.Errorf("%s: got %q want %q", name, got, want)
		}
	}
}

func TestUnknownPrefixIs404(t *testing.T) {
	targets := map[string]*url.URL{"dramabox": upstream(t, "x", `{"status":"ok"}`)}
	h := routes(targets, quiet())
	for _, path := range []string{"/", "/nope/v1/dramas", "/dramabox"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, rec.Code)
		}
	}
}

func TestDramaWavePrefixIsDisabled(t *testing.T) {
	targets := map[string]*url.URL{"dramabox": upstream(t, "x", `{"status":"ok"}`)}
	rec := httptest.NewRecorder()
	routes(targets, quiet()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dramawave/v1/dramas", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled DramaWave route: status %d, want 404", rec.Code)
	}
}

func TestDramaWaveChildIsExplicitlyOptIn(t *testing.T) {
	t.Setenv("DRAMAWAVE_ENABLED", "false")
	for _, p := range activeProviders() {
		if p.name == "dramawave" {
			t.Fatal("DramaWave child started while disabled")
		}
	}
	t.Setenv("DRAMAWAVE_ENABLED", "true")
	for _, p := range activeProviders() {
		if p.name == "dramawave" {
			if p.binary != "dw-api" || p.addr != "127.0.0.1:8081" || p.dsnEnv != "DRAMAWAVE_DATABASE_URL" {
				t.Fatalf("unexpected DramaWave child config: %+v", p)
			}
			return
		}
	}
	t.Fatal("DramaWave child missing while enabled")
}

func TestHealthAggregates(t *testing.T) {
	good := map[string]*url.URL{
		"dramabox":  upstream(t, "", `{"status":"ok"}`),
		"reelshort": upstream(t, "", `{"status":"ok"}`),
	}
	rec := httptest.NewRecorder()
	routes(good, quiet()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthy fleet: status %d", rec.Code)
	}
	var body struct {
		Status     string         `json:"status"`
		Connectors map[string]any `json:"connectors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "ok" || len(body.Connectors) != 2 {
		t.Errorf("unexpected health body: %s", rec.Body.String())
	}

	// One unreachable connector must make the unit unhealthy.
	bad := map[string]*url.URL{
		"dramabox":  upstream(t, "", `{"status":"ok"}`),
		"reelshort": {Scheme: "http", Host: "127.0.0.1:1"},
	}
	rec = httptest.NewRecorder()
	routes(bad, quiet()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("degraded fleet: status %d, want 503", rec.Code)
	}
}

func TestExternalProviderDoesNotAffectGatewayLiveness(t *testing.T) {
	local := upstream(t, "reelshort", `{}`)
	targets := map[string]*url.URL{
		"dramabox":  {Scheme: "http", Host: "127.0.0.1:1"},
		"reelshort": local,
	}
	h := routesWithHealth(targets, map[string]*url.URL{"reelshort": local}, quiet())
	for path, want := range map[string]int{
		"/healthz":             http.StatusOK,
		"/providers/healthz":   http.StatusServiceUnavailable,
		"/dramabox/v1/dramas":  http.StatusBadGateway,
		"/reelshort/v1/dramas": http.StatusOK,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("%s: got %d, want %d", path, rec.Code, want)
		}
	}
}

func TestProviderTargetsExternalMigration(t *testing.T) {
	active := []provider{
		{name: "dramabox", addr: "127.0.0.1:8080"},
		{name: "reelshort", addr: "127.0.0.1:8082"},
	}
	t.Setenv("DRAMABOX_UPSTREAM_URL", "http://dramabox:8080/")
	t.Setenv("REELSHORT_UPSTREAM_URL", "")
	targets, local, err := providerTargets(active)
	if err != nil || len(local) != 1 || local[0].name != "reelshort" || targets["dramabox"].String() != "http://dramabox:8080" {
		t.Fatalf("targets=%v local=%v err=%v", targets, local, err)
	}
	for _, value := range []string{"dramabox:8080", "http://user:pass@host", "http://host/path", "http://host?x=1"} {
		t.Setenv("DRAMABOX_UPSTREAM_URL", value)
		if _, _, err := providerTargets(active); err == nil {
			t.Errorf("accepted invalid upstream %q", value)
		}
	}
}

func TestExternalProviderFailureKeepsGatewayAndOtherProviderServing(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	good := upstream(t, "reelshort", `{}`)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestExternalGatewayHelper$")
	cmd.Env = append(os.Environ(),
		"GATEWAY_PROCESS_HELPER=1",
		fmt.Sprintf("PORT=%d", port),
		"DRAMABOX_UPSTREAM_URL="+broken.URL,
		"REELSHORT_UPSTREAM_URL="+good.String(),
		"GOODSHORT_UPSTREAM_URL="+good.String(),
		"DRAMAWAVE_ENABLED=false", "NETSHORT_ENABLED=false", "FLICKREELS_ENABLED=false",
		"SHORTTV_ENABLED=false", "MOBOREELS_ENABLED=false", "DRAMANOVA_ENABLED=false", "VIGLOO_ENABLED=false",
	)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Start(); err != nil {
		broken.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			broken.Close()
			t.Fatal("external-only gateway did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	broken.Close()
	for path, want := range map[string]int{"/healthz": 200, "/providers/healthz": 503, "/reelshort/v1/dramas": 200} {
		resp, err := client.Get(base + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: got %d, want %d", path, resp.StatusCode, want)
		}
	}
}

func TestExternalGatewayHelper(t *testing.T) {
	if os.Getenv("GATEWAY_PROCESS_HELPER") == "1" {
		main()
	}
}

func TestShutdownChildrenSkipsAlreadyExitedChild(t *testing.T) {
	done := make(chan struct{})
	close(done)
	// A completed child has already been waited and may no longer have a
	// Process handle. Shutdown must not attempt to signal it.
	shutdownChildren([]*childProcess{{cmd: &exec.Cmd{}, done: done}}, quiet())
}

func TestShutdownChildrenSendsTermAndWaits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the connector runtime is Linux and Windows does not implement SIGTERM")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestConnectorShutdownHelper$")
	cmd.Env = append(os.Environ(), "CONNECTOR_SHUTDOWN_HELPER=1")
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child := &childProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(child.done)
	}()
	shutdownChildren([]*childProcess{child}, quiet())
	select {
	case <-child.done:
	case <-time.After(2 * time.Second):
		t.Fatal("child did not exit and get reaped after SIGTERM")
	}
}

func TestConnectorShutdownHelper(t *testing.T) {
	if !strings.EqualFold(os.Getenv("CONNECTOR_SHUTDOWN_HELPER"), "1") {
		return
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	<-signals
	os.Exit(0)
}
