package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/auth"
	"github.com/ac-kurniawan/omnigo/internal/config"
	"github.com/ac-kurniawan/omnigo/internal/provider"
	"github.com/ac-kurniawan/omnigo/internal/provider/antigravity"
	"github.com/ac-kurniawan/omnigo/internal/provider/codex"
	"github.com/ac-kurniawan/omnigo/internal/quota"
	"github.com/ac-kurniawan/omnigo/internal/vault"
)

func TestSharedTransportReusesConnections(t *testing.T) {
	provider.Register("openai-pool-test", provider.NewOpenAI)
	var conns atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	upstream.Start()
	defer upstream.Close()

	cfg := &config.Config{
		Providers: []config.Provider{{Name: "pool", Type: "openai-pool-test", BaseURL: upstream.URL, Models: []string{"gpt-4o"}}},
	}
	raw, hash, prefix, _ := auth.GenerateKey()
	v := &vault.Vault{ClientKeys: []vault.ClientKey{{ID: "k1", KeyHash: hash, Prefix: prefix, Active: true}}}
	router := testRouter(t, cfg, v)

	for i := range 3 {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"pool/gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+raw)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d status = %d body = %s", i+1, rr.Code, rr.Body.String())
		}
	}
	if got := conns.Load(); got != 1 {
		t.Fatalf("upstream TCP connections = %d, want 1 (keep-alive reuse)", got)
	}
}

// A provider configured with a long timeout must be allowed to wait for
// response headers that long: a hardcoded transport cap would undercut it for
// every provider sharing the pool, since the pool is shared and the cap cannot
// vary per provider.
func TestSharedTransportDoesNotCapTimeToFirstByte(t *testing.T) {
	if got := newSharedTransport().ResponseHeaderTimeout; got != 0 {
		t.Fatalf("ResponseHeaderTimeout = %v, want 0 (bounded per request by the configured timeout)", got)
	}
}

func TestRegistryKeepsDisabledProvidersForInternalEndpoints(t *testing.T) {
	provider.Register("disabled-registry-test", func(cfg provider.Config, store provider.CredStore) provider.Provider {
		return &fakeProvider{name: cfg.Name}
	})
	registry := newProviderRegistry(vault.NewMemoryStore(&vault.Vault{}))
	cfg := &config.Config{Providers: []config.Provider{{Name: "off", Type: "disabled-registry-test", Disabled: true}}}
	registry.ensure(cfg)
	if _, ok := registry.Get(cfg, "off"); !ok {
		t.Fatal("disabled provider should still be cached for dashboard test/refresh endpoints")
	}
}

func TestRegistryReusesCodexProviderAndCredentialsAcrossReload(t *testing.T) {
	var builds atomic.Int32
	provider.Register("codex-reload-test", func(cfg provider.Config, store provider.CredStore) provider.Provider {
		builds.Add(1)
		return &fakeProvider{name: cfg.Name}
	})
	store := vault.NewMemoryStore(&vault.Vault{ProviderSecrets: map[string]vault.ProviderSecret{
		"codex-main": {AccessToken: "access", RefreshToken: "refresh", AccountID: "account"},
	}})
	registry := newProviderRegistry(store)
	cfg := &config.Config{Providers: []config.Provider{{Name: "codex-main", Type: "codex-reload-test", Models: []string{"gpt-old"}}}}
	first, ok := registry.Get(cfg, "codex-main")
	if !ok {
		t.Fatal("Codex provider missing")
	}
	cfg2 := &config.Config{Providers: []config.Provider{{Name: "codex-main", Type: "codex-reload-test", Models: []string{"gpt-new"}}}}
	second, ok := registry.Get(cfg2, "codex-main")
	if !ok || first != second || builds.Load() != 1 {
		t.Fatalf("provider reuse = %v, builds = %d", first == second, builds.Load())
	}
	secret := store.Get().Accounts("codex-main")[0]
	if secret.RefreshToken != "refresh" || secret.AccountID != "account" {
		t.Fatalf("credentials changed across reload: %+v", secret)
	}
}

// A changed stream timeout must rebuild the provider: reusing the cached
// instance would silently keep imposing the previous budget after a reload.
func TestRegistryRebuildsProviderOnStreamTimeoutChange(t *testing.T) {
	var got provider.Config
	provider.Register("stream-timeout-reload-test", func(cfg provider.Config, store provider.CredStore) provider.Provider {
		got = cfg
		return &fakeProvider{name: cfg.Name}
	})
	registry := newProviderRegistry(vault.NewMemoryStore(&vault.Vault{}))
	cfg := &config.Config{Providers: []config.Provider{{Name: "p", Type: "stream-timeout-reload-test", StreamTimeout: "1m"}}}
	if _, ok := registry.Get(cfg, "p"); !ok {
		t.Fatal("provider missing")
	}
	if got.StreamTimeout != time.Minute {
		t.Fatalf("stream timeout = %v, want 1m", got.StreamTimeout)
	}

	cfg2 := &config.Config{Providers: []config.Provider{{Name: "p", Type: "stream-timeout-reload-test", StreamTimeout: "9m"}}}
	if _, ok := registry.Get(cfg2, "p"); !ok {
		t.Fatal("provider missing after reload")
	}
	if got.StreamTimeout != 9*time.Minute {
		t.Fatalf("stream timeout after reload = %v, want 9m (provider was reused)", got.StreamTimeout)
	}
}

func providerClient(p provider.Provider) (*http.Client, bool) {
	type clientHolder interface{ Client() *http.Client }
	holder, ok := p.(clientHolder)
	if !ok {
		return nil, false
	}
	return holder.Client(), true
}

// Replaces the old shared-pool expectation: unary calls no longer ride the
// registry transport, so construction must leave a sentinel transport intact.
func TestConstructingProvidersDoesNotMutateUnaryTransport(t *testing.T) {
	agySaved := antigravity.UnaryTransport()
	cxSaved := codex.UnaryTransport()
	t.Cleanup(func() {
		antigravity.SetHTTPTransport(agySaved)
		codex.SetHTTPTransport(cxSaved)
	})
	agySentinel := &http.Transport{}
	cxSentinel := &http.Transport{}
	antigravity.SetHTTPTransport(agySentinel)
	codex.SetHTTPTransport(cxSentinel)

	registry := newProviderRegistry(vault.NewMemoryStore(&vault.Vault{}))
	cfg := &config.Config{Providers: []config.Provider{
		{Name: "agy", Type: "antigravity"},
		{Name: "cx", Type: "codex"},
	}}
	registry.ensure(cfg)

	if got := antigravity.UnaryTransport(); got != agySentinel {
		t.Fatalf("antigravity unary transport = %T, want sentinel unchanged", got)
	}
	if got := codex.UnaryTransport(); got != cxSentinel {
		t.Fatalf("codex unary transport = %T, want sentinel unchanged", got)
	}
	if got := antigravity.UnaryTimeout(); got != 15*time.Second {
		t.Fatalf("antigravity unary timeout = %v, want 15s", got)
	}
	if got := codex.UnaryTimeout(); got != 15*time.Second {
		t.Fatalf("codex unary timeout = %v, want 15s", got)
	}

	agy, ok := registry.Get(cfg, "agy")
	if !ok {
		t.Fatal("antigravity provider missing")
	}
	cx, ok := registry.Get(cfg, "cx")
	if !ok {
		t.Fatal("codex provider missing")
	}
	agyStream, ok := providerClient(agy)
	if !ok {
		t.Fatal("antigravity streaming client missing")
	}
	cxStream, ok := providerClient(cx)
	if !ok {
		t.Fatal("codex streaming client missing")
	}
	if agyStream.Timeout != 0 || cxStream.Timeout != 0 {
		t.Fatalf("streaming timeouts = %v, %v; want unbounded", agyStream.Timeout, cxStream.Timeout)
	}
}

func BenchmarkBuildProviderPerRequest(b *testing.B) {
	provider.Register("bench-baseline", func(cfg provider.Config, store provider.CredStore) provider.Provider {
		return &fakeProvider{name: cfg.Name}
	})
	pc := config.Provider{Name: "bench", Type: "bench-baseline", BaseURL: "https://x"}
	store := vault.NewMemoryStore(&vault.Vault{})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := buildProvider(pc, store, nil, config.Timeouts{Request: 20 * time.Second, Stream: 10 * time.Minute}, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// A quota-cap change alone must rebuild the provider: the cached instance
// carries the old caps into its quota math.
func TestRegistryRebuildsProviderOnQuotaCapChange(t *testing.T) {
	var builds atomic.Int32
	var lastQuota provider.QuotaConfig
	provider.Register("quota-cap-reload-test", func(cfg provider.Config, store provider.CredStore) provider.Provider {
		builds.Add(1)
		lastQuota = cfg.Quota
		return &fakeProvider{name: cfg.Name}
	})
	registry := newProviderRegistry(vault.NewMemoryStore(&vault.Vault{}))
	cfg := &config.Config{Providers: []config.Provider{{Name: "p", Type: "quota-cap-reload-test", Quota: config.ProviderQuota{MonthlyCredits: 10}}}}
	if _, ok := registry.Get(cfg, "p"); !ok {
		t.Fatal("provider missing")
	}
	if lastQuota.MonthlyCredits != 10 {
		t.Fatalf("quota = %+v, want monthly 10", lastQuota)
	}

	cfg2 := &config.Config{Providers: []config.Provider{{Name: "p", Type: "quota-cap-reload-test", Quota: config.ProviderQuota{MonthlyCredits: 42}}}}
	if _, ok := registry.Get(cfg2, "p"); !ok {
		t.Fatal("provider missing after reload")
	}
	if builds.Load() != 2 {
		t.Fatalf("builds = %d, want 2 (provider reused across quota-cap change)", builds.Load())
	}
	if lastQuota.MonthlyCredits != 42 {
		t.Fatalf("provider quota after reload = %+v, want monthly 42", lastQuota)
	}
}

// max_concurrency wraps the serving provider in a limiter that does not carry
// the quota interfaces. Targets, fetch, observer registration, and draining
// must still reach the concrete provider through the unwrapped entry.
func TestQuotaInterfacesSurviveConcurrencyLimit(t *testing.T) {
	concrete := &quotaTestProvider{snapshot: quota.AccountSnapshot{Status: quota.StatusAvailable}}
	provider.Register("quota-limit-test", func(cfg provider.Config, store provider.CredStore) provider.Provider {
		return concrete
	})
	store := vault.NewMemoryStore(&vault.Vault{
		ProviderAccounts: map[string][]vault.ProviderSecret{
			"lim": {{AccountID: "acct-1", Email: "a@b.com"}},
		},
	})
	reg := newProviderRegistry(store)
	reg.quotaCache = quota.NewCache()
	cfg := &config.Config{Providers: []config.Provider{{
		Name: "lim", Type: "quota-limit-test", MaxConcurrency: 1,
	}}}
	if _, ok := reg.Get(cfg, "lim"); !ok {
		t.Fatal("provider missing")
	}

	targets := reg.quotaTargets(func() *config.Config { return cfg })()
	if len(targets) != 1 {
		t.Fatalf("targets = %+v, want the limited provider's account", targets)
	}

	snap, err := reg.quotaFetch(func() *config.Config { return cfg })(context.Background(), "lim", "acct-1:a@b.com")
	if err != nil {
		t.Fatalf("quotaFetch behind limit: %v", err)
	}
	if snap.Status != quota.StatusAvailable {
		t.Fatalf("status = %s", snap.Status)
	}

	if concrete.observer == nil {
		t.Fatal("quota observer never reached the concrete provider behind the limiter")
	}

	reg.quotaDrainer(func() *config.Config { return cfg })("lim", "acct-1:a@b.com", "", 10*time.Minute, "quota")
	if got := concrete.drains["acct-1:a@b.com"]; got != 10*time.Minute {
		t.Fatalf("drain behind limit did not reach concrete provider: %v", concrete.drains)
	}
}
