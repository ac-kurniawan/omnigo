package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/auth"
	"github.com/ac-kurniawan/omnigo/internal/config"
	"github.com/ac-kurniawan/omnigo/internal/observability"
	"github.com/ac-kurniawan/omnigo/internal/provider"
	"github.com/ac-kurniawan/omnigo/internal/vault"
	"github.com/ac-kurniawan/omnigo/internal/version"
)

func TestAppServesDashboardAndGateV1(t *testing.T) {
	t.Setenv("OMNIGO_DASH_USER", "operator")
	t.Setenv("OMNIGO_DASH_PASS", "s3cret")
	cfg := &config.Config{
		Server:    config.Server{Host: "127.0.0.1", Port: 8080},
		Providers: []config.Provider{{Name: "openai", Type: "openai", BaseURL: "https://x", Models: []string{"gpt-4o"}}},
		Combos:    []config.Combo{{Name: "auto", Strategy: "priority"}},
	}
	store := vault.NewMemoryStore(&vault.Vault{ProviderSecrets: map[string]vault.ProviderSecret{}})
	app, _ := newApp(func() *config.Config { return cfg }, store, func(fn func(*config.Config) error) error {
		return fn(cfg)
	}, nil, nil, nil, nil)

	rr := httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest("GET", "/health", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"status":"ok"`) || !strings.Contains(rr.Body.String(), `"version":"`+version.Value+`"`) {
		t.Fatalf("health: status %d body %s", rr.Code, rr.Body.String())
	}

	// Unauthenticated request to dashboard is rejected by default (401)
	rr = httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("dashboard without auth: status %d, want 401", rr.Code)
	}

	// Authenticated request to dashboard with default credentials succeeds (200)
	rr = httptest.NewRecorder()
	dashReq := httptest.NewRequest("GET", "/", nil)
	dashReq.SetBasicAuth("operator", "s3cret")
	app.ServeHTTP(rr, dashReq)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "openai") {
		t.Fatalf("dashboard with default auth: status %d body %s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/models", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/models without key: status %d, want 401", rr.Code)
	}
}

func TestAppKeepsV1ProtectedFromDashboardCredentials(t *testing.T) {
	cfg := &config.Config{}
	app, _ := newApp(func() *config.Config { return cfg }, vault.NewMemoryStore(&vault.Vault{}), nil, nil, nil, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Host = "omnigo.test"
	req.Header.Set("Origin", "http://omnigo.test")
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-Omnigo-CSRF", "dashboard-token")
	req.AddCookie(&http.Cookie{Name: "omnigo_csrf", Value: "dashboard-token"})
	rr := httptest.NewRecorder()
	app.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized || !strings.Contains(rr.Body.String(), `"code":"invalid_api_key"`) {
		t.Fatalf("status = %d, body %s", rr.Code, rr.Body.String())
	}
}

func TestAppDashboardDisabledInConfig(t *testing.T) {
	t.Setenv("OMNIGO_DASH_USER", "operator")
	t.Setenv("OMNIGO_DASH_PASS", "s3cret")
	off := false
	cfg := &config.Config{Dashboard: config.Dashboard{Enabled: &off}}
	app, _ := newApp(func() *config.Config { return cfg }, vault.NewMemoryStore(&vault.Vault{}), nil, nil, nil, nil, nil)

	// The whole dashboard surface is absent while disabled, basic auth included.
	for _, path := range []string{"/", "/providers", "/static/htmx.min.js"} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.SetBasicAuth("operator", "s3cret")
		app.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, rr.Code)
		}
	}

	// The gateway is unaffected.
	rr := httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/health: status = %d, want 200", rr.Code)
	}
	rr = httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/models: status = %d, want 401", rr.Code)
	}

	// Re-enabling via reload restores the dashboard without a restart.
	on := true
	cfg.Dashboard.Enabled = &on
	rr = httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("re-enabled: status = %d, want 401 (basic auth restored)", rr.Code)
	}
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetBasicAuth("operator", "s3cret")
	app.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("re-enabled authenticated: status = %d, want 200", rr.Code)
	}
}

func TestReloadSwapsConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	authPath := filepath.Join(dir, "auth.yaml")
	key := bytes.Repeat([]byte{0xAB}, 32)

	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := newState(cfgPath, authPath, key)
	if err != nil {
		t.Fatal(err)
	}
	if s.getCfg().Server.Port != 8080 {
		t.Fatalf("port = %d, want 8080", s.getCfg().Server.Port)
	}

	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 9090\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if s.getCfg().Server.Port != 9090 {
		t.Fatalf("port = %d, want 9090 after reload", s.getCfg().Server.Port)
	}
}

func TestPlaygroundDashboardAndV1TelemetryIntegration(t *testing.T) {
	t.Setenv("OMNIGO_DASH_USER", "operator")
	t.Setenv("OMNIGO_DASH_PASS", "s3cret")
	rawKey, hash, prefix, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Providers: []config.Provider{
			{Name: "openai-test", Type: "openai-test", Models: []string{"gpt-test"}},
		},
		Combos: []config.Combo{
			{Name: "auto-test", Strategy: "priority", Targets: []config.ComboTarget{{Provider: "openai-test", Model: "gpt-test"}}},
		},
	}
	v := &vault.Vault{
		ClientKeys: []vault.ClientKey{
			{ID: "k1", Name: "test-client", KeyHash: hash, Prefix: prefix, Active: true},
		},
	}
	store := vault.NewMemoryStore(v)

	provider.Register("openai-test", func(pcfg provider.Config, cstore provider.CredStore) provider.Provider {
		return &fakeProvider{
			name: pcfg.Name,
			chat: func(r provider.ChatRequest) error {
				return nil
			},
		}
	})

	app, _ := newApp(func() *config.Config { return cfg }, store, nil, nil, nil, nil, nil)

	// 1. Dashboard renders the Inspector & Playground
	dashReq := httptest.NewRequest(http.MethodGet, "/", nil)
	dashReq.SetBasicAuth("operator", "s3cret")
	dashRec := httptest.NewRecorder()
	app.ServeHTTP(dashRec, dashReq)
	if dashRec.Code != http.StatusOK {
		t.Fatalf("dashboard status = %d, want 200", dashRec.Code)
	}
	dashBody := dashRec.Body.String()
	for _, token := range []string{
		"Gateway Inspector &amp; Playground",
		"playground-key",
		"playground-prompt",
		"playground-send-btn",
		"telemetry-traceid",
		"50,000",
		"auto-test (strategy: priority)",
	} {
		if !strings.Contains(dashBody, token) {
			t.Errorf("dashboard missing playground element %q", token)
		}
	}

	// 2. Client executes request with key against /v1/chat/completions and receives W3C trace & OpenTelemetry headers
	chatBody := `{"model":"auto-test","messages":[{"role":"user","content":"test hello"}]}`
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody))
	chatReq.Header.Set("Authorization", "Bearer "+rawKey)
	chatReq.Header.Set("Content-Type", "application/json")
	inboundTrace := "00-11223344556677889900aabbccddeeff-aabbccddeeff0011-01"
	chatReq.Header.Set("traceparent", inboundTrace)

	chatRec := httptest.NewRecorder()
	app.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK {
		t.Fatalf("chat status = %d, body %s", chatRec.Code, chatRec.Body.String())
	}

	respHeaders := chatRec.Result().Header
	traceparent := respHeaders.Get("traceparent")
	if !strings.HasPrefix(traceparent, "00-11223344556677889900aabbccddeeff-") {
		t.Errorf("expected preserved trace ID, got %q", traceparent)
	}
	serverTiming := respHeaders.Get("Server-Timing")
	if !strings.Contains(serverTiming, `gen_ai.system;desc="openai-test"`) {
		t.Errorf("expected gen_ai.system in Server-Timing, got %q", serverTiming)
	}
	if !strings.Contains(serverTiming, `gen_ai.response.model;desc="gpt-test"`) {
		t.Errorf("expected gen_ai.response.model in Server-Timing, got %q", serverTiming)
	}
	if prov := respHeaders.Get("X-OmniGo-Provider"); prov != "openai-test" {
		t.Errorf("expected X-OmniGo-Provider = openai-test, got %q", prov)
	}
	if mod := respHeaders.Get("X-OmniGo-Model"); mod != "gpt-test" {
		t.Errorf("expected X-OmniGo-Model = gpt-test, got %q", mod)
	}
}

func TestActuatorMetricsEndToEndWithApp(t *testing.T) {
	on := true
	cfg := &config.Config{
		Observability: config.Observability{Metrics: &on},
		Providers:     []config.Provider{{Name: "prov-live", Type: "prov-live", Models: []string{"live-m"}}},
	}
	rawKey, hash, prefix, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	store := vault.NewMemoryStore(&vault.Vault{
		ClientKeys: []vault.ClientKey{{ID: "k1", KeyHash: hash, Prefix: prefix, Active: true}},
	})
	provider.Register("prov-live", func(pcfg provider.Config, cstore provider.CredStore) provider.Provider {
		return &fakeProvider{name: pcfg.Name}
	})

	metrics, err := observability.New(func() bool {
		return cfg.Observability.MetricsEnabled()
	}, "integration-test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = metrics.Shutdown(context.Background()) }()

	app, _ := newApp(func() *config.Config { return cfg }, store, nil, nil, metrics, nil, nil)

	// 1. Initially scrape works and shows the service resource
	rr := httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/actuator/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("actuator status = %d, want 200", rr.Code)
	}

	// 2. Client executes /v1/chat/completions through the middleware
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"prov-live/live-m","messages":[]}`))
	chatReq.Header.Set("Authorization", "Bearer "+rawKey)
	chatRec := httptest.NewRecorder()
	app.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK {
		t.Fatalf("chat status = %d, body = %s", chatRec.Code, chatRec.Body.String())
	}

	// 3. Scrape exposes the recorded HTTP duration and provider request count
	rr = httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/actuator/metrics", nil))
	body := rr.Body.String()
	for _, want := range []string{
		"http_server_request_duration_seconds",
		`http_route="/v1/chat/completions"`,
		"omnigo_provider_requests_total",
		`gen_ai_system="prov-live"`,
		`result="success"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape missing %q\n---\n%s", want, body)
		}
	}

	// 4. Disabling metrics in config flips the endpoint to 404 without a restart
	off := false
	cfg.Observability.Metrics = &off
	rr = httptest.NewRecorder()
	app.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/actuator/metrics", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d, want 404", rr.Code)
	}
}

func TestServerTimeoutsFollowStreamBudget(t *testing.T) {
	def := serverTimeouts(nil)
	if def.Drain != 15*time.Minute {
		t.Fatalf("default drain = %v, want 15m (server stream_timeout)", def.Drain)
	}
	if def.ReadTimeout <= 0 {
		t.Fatalf("ReadTimeout = %v, want a positive body cap", def.ReadTimeout)
	}
	if def.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 10s", def.ReadHeaderTimeout)
	}
	if def.IdleTimeout != idleTimeout {
		t.Fatalf("IdleTimeout = %v, want %v", def.IdleTimeout, idleTimeout)
	}
	if def.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %v, want 0 so a healthy generation is not cut", def.WriteTimeout)
	}

	short := serverTimeouts(&config.Config{Server: config.Server{StreamTimeout: "45s"}})
	if short.Drain != 45*time.Second {
		t.Fatalf("short drain = %v, want 45s", short.Drain)
	}

	huge := serverTimeouts(&config.Config{Server: config.Server{StreamTimeout: "2h"}})
	if huge.Drain != maxShutdownDrain {
		t.Fatalf("capped drain = %v, want hard cap %v", huge.Drain, maxShutdownDrain)
	}

	unbounded := serverTimeouts(&config.Config{Server: config.Server{StreamTimeout: "0s"}})
	if unbounded.Drain != maxShutdownDrain {
		t.Fatalf("unbounded drain = %v, want hard cap %v so a hung process still exits", unbounded.Drain, maxShutdownDrain)
	}
}

func TestApplyServerTimeoutsLeavesWriteUnset(t *testing.T) {
	cfg := &config.Config{Server: config.Server{StreamTimeout: "15m"}}
	srv := &http.Server{}
	applyServerTimeouts(srv, cfg)
	want := serverTimeouts(cfg)
	if srv.ReadTimeout != want.ReadTimeout || srv.ReadHeaderTimeout != want.ReadHeaderTimeout || srv.IdleTimeout != want.IdleTimeout {
		t.Fatalf("server timeouts = read %v header %v idle %v, want %v %v %v", srv.ReadTimeout, srv.ReadHeaderTimeout, srv.IdleTimeout, want.ReadTimeout, want.ReadHeaderTimeout, want.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %v, want unset", srv.WriteTimeout)
	}
	if got := shutdownDrain(cfg); got != want.Drain {
		t.Fatalf("shutdown drain = %v, want %v", got, want.Drain)
	}
}

type fakeProvider struct {
	name string
	chat func(r provider.ChatRequest) error
}

func (f *fakeProvider) Name() string { return f.name }

func (f *fakeProvider) ChatCompletion(ctx context.Context, r provider.ChatRequest, w http.ResponseWriter) error {
	if f.chat != nil {
		if err := f.chat(r); err != nil {
			return err
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	return nil
}

func (f *fakeProvider) Models(ctx context.Context) ([]provider.Model, error) {
	return []provider.Model{{ID: "gpt-test", Name: "gpt-test"}}, nil
}

func (f *fakeProvider) Test(ctx context.Context) provider.TestResult {
	return provider.TestResult{OK: true, LatencyMS: 10}
}

func writeStateFiles(t *testing.T, dir string, key []byte, port int, corruptAuth bool) (cfgPath, authPath string) {
	t.Helper()
	cfgPath = filepath.Join(dir, "config.yaml")
	authPath = filepath.Join(dir, "auth.yaml")
	cfgYAML := "server:\n  host: 127.0.0.1\n  port: " + itoaTest(port) + "\nproviders:\n  - name: openai\n    type: openai\n    base_url: https://x\n    models: [gpt-4o]\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if corruptAuth {
		if err := os.WriteFile(authPath, []byte("not a valid vault"), 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		v := &vault.Vault{
			ProviderSecrets:  map[string]vault.ProviderSecret{},
			ProviderAccounts: map[string][]vault.ProviderSecret{},
		}
		if err := vault.Save(authPath, key, v); err != nil {
			t.Fatal(err)
		}
	}
	return cfgPath, authPath
}

func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	b := []byte{}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

// A vault failure during reload must not publish the new config.
func TestReloadVaultFailureKeepsOldConfig(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	cfgPath, authPath := writeStateFiles(t, dir, key, 8080, false)
	state, err := newState(cfgPath, authPath, key)
	if err != nil {
		t.Fatalf("newState: %v", err)
	}
	if got := state.getCfg().Server.Port; got != 8080 {
		t.Fatalf("port = %d, want 8080", got)
	}
	oldVault := state.store.Get()

	// Change port and corrupt the vault.
	writeStateFiles(t, dir, key, 9090, true)
	if err := state.reload(); err == nil {
		t.Fatal("expected reload error")
	}
	if got := state.getCfg().Server.Port; got != 8080 {
		t.Fatalf("port after failed reload = %d, want 8080", got)
	}
	if state.store.Get() != oldVault {
		t.Fatal("vault replaced despite reload failure")
	}
}

func TestConcurrentMutateAndReloadStayConsistent(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	for i := range key {
		key[i] = 1
	}
	cfgPath, authPath := writeStateFiles(t, dir, key, 8080, false)
	state, err := newState(cfgPath, authPath, key)
	if err != nil {
		t.Fatalf("newState: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		port := 9000 + i
		go func(port int) {
			defer wg.Done()
			_ = state.mutate(func(c *config.Config) error {
				c.Server.Port = port
				return nil
			})
		}(port)
		go func() {
			defer wg.Done()
			_ = state.reload()
		}()
	}
	wg.Wait()
	onDisk, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load disk: %v", err)
	}
	if state.getCfg().Server.Port != onDisk.Server.Port {
		t.Fatalf("live port %d != disk port %d", state.getCfg().Server.Port, onDisk.Server.Port)
	}
	if state.store.Get() == nil {
		t.Fatal("vault nil")
	}
	// Vault must still load with the key.
	if _, err := vault.Load(authPath, key); err != nil {
		t.Fatalf("vault load: %v", err)
	}
}

type orderRecorder struct {
	mu    sync.Mutex
	order []string
}

func (o *orderRecorder) add(s string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.order = append(o.order, s)
}

func (o *orderRecorder) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.order...)
}

type recordingListener struct {
	net.Listener
	rec  *orderRecorder
	once sync.Once
}

func (l *recordingListener) Close() error {
	l.once.Do(func() { l.rec.add("shutdown-close-listener") })
	return l.Listener.Close()
}

type fakeFlusher struct {
	rec       *orderRecorder
	handlerOK *atomic.Bool
	sawOK     atomic.Bool
}

func (f *fakeFlusher) Flush() error {
	if f.handlerOK != nil && f.handlerOK.Load() {
		f.sawOK.Store(true)
	}
	f.rec.add("flush")
	return nil
}

type fakeIdleCloser struct{ rec *orderRecorder }

func (f *fakeIdleCloser) CloseIdleConnections() { f.rec.add("idle") }

func TestShutdownServerSecondSignalShortensDrain(t *testing.T) {
	rec := &orderRecorder{}
	release := make(chan struct{})
	defer close(release)
	handlerDone := &atomic.Bool{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		handlerDone.Store(true)
		_, _ = w.Write([]byte("[DONE]"))
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(&recordingListener{Listener: ln, rec: rec}) }()

	// Blocked in-flight request.
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()
	// Give the request time to reach the handler.
	time.Sleep(100 * time.Millisecond)

	sigs := make(chan os.Signal, 2)
	cancel := func() { rec.add("cancel") }
	flusher := &fakeFlusher{rec: rec, handlerOK: handlerDone}
	idle := &fakeIdleCloser{rec: rec}

	done := make(chan error, 1)
	go func() {
		done <- shutdownServer(srv, time.Minute, cancel, flusher, idle, sigs)
	}()
	// One signal to the shutdown helper shortens the drain.
	time.Sleep(100 * time.Millisecond)
	sigs <- syscall.SIGTERM

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not return promptly after second signal")
	}
	order := rec.snapshot()
	t.Logf("order=%v", order)
	// cancel must precede listener close (Shutdown), flush after listener
	// close, idle last.
	idx := map[string]int{}
	for i, s := range order {
		if _, ok := idx[s]; !ok {
			idx[s] = i
		}
	}
	for _, want := range []string{"cancel", "shutdown-close-listener", "flush", "idle"} {
		if _, ok := idx[want]; !ok {
			t.Fatalf("missing %q in order %v", want, order)
		}
	}
	if !(idx["cancel"] < idx["shutdown-close-listener"] && idx["shutdown-close-listener"] < idx["flush"] && idx["flush"] < idx["idle"]) {
		t.Fatalf("order = %v", order)
	}
	_ = reqDone
}

func TestShutdownServerDrainsInFlightThenFlushes(t *testing.T) {
	rec := &orderRecorder{}
	release := make(chan struct{})
	handlerDone := &atomic.Bool{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = w.Write([]byte("[DONE]"))
		handlerDone.Store(true)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ln) }()

	bodyCh := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err != nil {
			bodyCh <- "err:" + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		bodyCh <- string(b)
	}()
	time.Sleep(100 * time.Millisecond)

	sigs := make(chan os.Signal, 2)
	flusher := &fakeFlusher{rec: rec, handlerOK: handlerDone}
	idle := &fakeIdleCloser{rec: rec}
	done := make(chan error, 1)
	go func() {
		done <- shutdownServer(srv, 5*time.Second, func() { rec.add("cancel") }, flusher, idle, sigs)
	}()
	time.Sleep(100 * time.Millisecond)
	close(release)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdownServer: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not return after drain")
	}
	select {
	case body := <-bodyCh:
		if body != "[DONE]" {
			t.Fatalf("body = %q, want [DONE]", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client did not receive [DONE] before shutdown returned")
	}
	if !flusher.sawOK.Load() {
		t.Fatalf("flush did not include late drain mark, order=%v", rec.snapshot())
	}
	<-serveDone
}
