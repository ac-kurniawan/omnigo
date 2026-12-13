package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/api"
	"github.com/ac-kurniawan/omnigo/internal/auth"
	"github.com/ac-kurniawan/omnigo/internal/cache"
	"github.com/ac-kurniawan/omnigo/internal/combo"
	"github.com/ac-kurniawan/omnigo/internal/config"
	"github.com/ac-kurniawan/omnigo/internal/dashboard"
	"github.com/ac-kurniawan/omnigo/internal/observability"
	"github.com/ac-kurniawan/omnigo/internal/observability/tracing"
	"github.com/ac-kurniawan/omnigo/internal/quota"
	"github.com/ac-kurniawan/omnigo/internal/vault"
	"github.com/ac-kurniawan/omnigo/internal/version"
)

// appState holds the reloadable config snapshot and the vault store.
type appState struct {
	cfgPath  string
	authPath string
	key      []byte
	store    *vault.Store

	mu  sync.Mutex
	cfg atomic.Pointer[config.Config]
}

func newState(cfgPath, authPath string, key []byte) (*appState, error) {
	s := &appState{cfgPath: cfgPath, authPath: authPath, key: key}
	store, err := vault.NewStore(authPath, key)
	if err != nil {
		return nil, err
	}
	s.store = store
	if err := s.reload(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *appState) reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reloadLocked()
}

// reloadLocked publishes the new config only after the vault (when present)
// has also loaded, so a corrupt auth file cannot leave a new config paired
// with the old vault. Caller must hold s.mu.
func (s *appState) reloadLocked() error {
	cfg, err := config.Load(s.cfgPath)
	if err != nil {
		return err
	}
	if _, err := os.Stat(s.authPath); err == nil {
		v, err := vault.Load(s.authPath, s.key)
		if err != nil {
			return err
		}
		s.store.Swap(v)
	} else if !os.IsNotExist(err) {
		return err
	}
	s.cfg.Store(cfg)
	return nil
}

func (s *appState) getCfg() *config.Config { return s.cfg.Load() }

// watch polls file mtimes and reloads when either changes.
func (s *appState) watch(ctx context.Context, interval time.Duration, metrics *observability.Metrics) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	cfgMod := modTime(s.cfgPath)
	authMod := modTime(s.authPath)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cm, am := modTime(s.cfgPath), modTime(s.authPath)
			if cm == cfgMod && am == authMod {
				continue
			}
			if err := s.reload(); err != nil {
				metrics.RecordConfigReload(false)
				log.Printf("reload: %v", err)
				continue
			}
			metrics.RecordConfigReload(true)
			cfgMod, authMod = cm, am
			log.Printf("config reloaded")
		}
	}
}

func modTime(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func (s *appState) mutate(fn func(*config.Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := config.Mutate(s.cfgPath, fn); err != nil {
		return err
	}
	return s.reloadLocked()
}

// newApp wires the HTTP handler. responseCache is created once in main from
// the startup config. A reload that flips cache.enabled off is honored per
// request; a reload that turns the cache on does not create an LRU if startup
// left this nil. Capacity is not resized on reload.
func newApp(getCfg func() *config.Config, store *vault.Store, mutate config.MutateFunc, tracker *combo.Tracker, metrics *observability.Metrics, quotaCache *quota.Cache, responseCache cache.CacheBackend) (http.Handler, *api.ProviderRuntime) {
	apiHandler, runtime := api.NewRouterWithQuota(getCfg, store, mutate, tracker, version.Value, metrics, quotaCache, responseCache)

	root := http.NewServeMux()
	root.Handle("/health", apiHandler)
	root.Handle("/actuator/", apiHandler)
	root.Handle("/v1/", apiHandler)
	root.Handle("/internal/", apiHandler)
	root.Handle("/", dashboard.NewHandlerWithQuota(getCfg, store, mutate, quotaCache, tracker))
	return metrics.Middleware(metrics.Tracer().Middleware(root)), runtime
}

// Server lifecycle bounds are transport concerns. Keep-alive stays fixed.
// Shutdown drain follows the configured stream budget so a generation still
// inside stream_timeout is not cut at a shorter deploy window, and is capped
// so a hung process still exits. ReadTimeout caps a request body that never
// finishes uploading. WriteTimeout stays unset: a value below stream_timeout
// would kill a healthy generation.
const (
	// idleTimeout closes keep-alive connections abandoned between requests.
	idleTimeout = 120 * time.Second
	// readHeaderTimeout bounds how long a client may take to send headers.
	readHeaderTimeout = 10 * time.Second
	// readTimeout bounds the request body after the headers. It is independent
	// of stream_timeout: the body is the client upload, not the generation.
	readTimeout = 60 * time.Second
	// maxShutdownDrain is the hard ceiling on how long Shutdown waits. A
	// stream_timeout of 0 (unbounded) or longer than this still exits here.
	maxShutdownDrain = 30 * time.Minute
)

// serverDeadlines is the http.Server timeout set derived from config.
type serverDeadlines struct {
	ReadTimeout       time.Duration
	ReadHeaderTimeout time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	Drain             time.Duration
}

// serverTimeouts returns the transport deadlines for cfg. A nil config uses
// the same defaults an unset stream_timeout would.
func serverTimeouts(cfg *config.Config) serverDeadlines {
	stream := 15 * time.Minute
	if cfg != nil {
		stream = cfg.DefaultStreamTimeout()
	}
	return serverDeadlines{
		ReadTimeout:       readTimeout,
		ReadHeaderTimeout: readHeaderTimeout,
		WriteTimeout:      0,
		IdleTimeout:       idleTimeout,
		Drain:             shutdownDrainFor(stream),
	}
}

// shutdownDrainFor waits as long as the stream budget, but never past
// maxShutdownDrain. A zero budget means streams are otherwise unbounded, so
// shutdown uses the hard cap rather than waiting forever.
func shutdownDrainFor(stream time.Duration) time.Duration {
	if stream <= 0 || stream > maxShutdownDrain {
		return maxShutdownDrain
	}
	return stream
}

// shutdownDrain is how long Shutdown waits for in-flight generations.
func shutdownDrain(cfg *config.Config) time.Duration {
	return serverTimeouts(cfg).Drain
}

type shutdownDrainFlusher interface {
	Flush() error
}

type shutdownIdleCloser interface {
	CloseIdleConnections()
}

// shutdownServer stops background work, drains in-flight requests up to the
// drain budget (a further signal on sigs shortens the wait), persists drain
// state recorded by requests that finished during the drain, then closes idle
// upstream connections.
func shutdownServer(srv *http.Server, drain time.Duration, cancel context.CancelFunc, tracker shutdownDrainFlusher, runtime shutdownIdleCloser, sigs <-chan os.Signal) error {
	cancel()
	drainCtx, drainCancel := context.WithTimeout(context.Background(), drain)
	defer drainCancel()

	done := make(chan struct{})
	go func() {
		select {
		case <-sigs:
			drainCancel()
		case <-drainCtx.Done():
		case <-done:
		}
	}()

	err := srv.Shutdown(drainCtx)
	if tracker != nil {
		if ferr := tracker.Flush(); ferr != nil {
			log.Printf("drain persistence: %v", ferr)
		}
	}
	if runtime != nil {
		runtime.CloseIdleConnections()
	}
	close(done)
	return err
}

// applyServerTimeouts copies the derived deadlines onto srv. WriteTimeout is
// left at zero on purpose.
func applyServerTimeouts(srv *http.Server, cfg *config.Config) {
	d := serverTimeouts(cfg)
	srv.ReadTimeout = d.ReadTimeout
	srv.ReadHeaderTimeout = d.ReadHeaderTimeout
	srv.WriteTimeout = d.WriteTimeout
	srv.IdleTimeout = d.IdleTimeout
}

func main() {
	dirFlag := flag.String("dir", "", "path to omnigo config directory (default: ~/.config/omnigo)")
	cfgFlag := flag.String("config", "", "path to config.yaml (overrides default in config dir)")
	keyFlag := flag.String("key", "", "path to secret key file (overrides default in config dir)")
	authFlag := flag.String("auth", "", "path to auth.yaml (overrides default in config dir)")
	envFlag := flag.String("env", ".env", "path to an env file loaded before anything else (missing file is ignored)")
	showVersion := flag.Bool("version", false, "display version and exit")
	flag.Parse()

	// The env file loads before paths resolve because OMNIGO_CONFIG_DIR is
	// read there. Real environment variables always win over the file.
	if err := config.LoadEnvFile(*envFlag); err != nil {
		log.Fatalf("env: %v", err)
	}

	if *showVersion {
		fmt.Printf("omnigo %s\n", version.Value)
		return
	}

	paths, err := config.ResolvePaths(*dirFlag, *cfgFlag, *authFlag, *keyFlag)
	if err != nil {
		log.Fatalf("paths: %v", err)
	}

	keyEnv := os.Getenv("OMNIGO_SECRET_KEY")
	if keyEnv == "" {
		keyEnv = os.Getenv("AIGO_SECRET_KEY")
	}
	key, err := vault.ResolveKey(keyEnv, paths.Key)
	if err != nil {
		log.Fatalf("secret key: %v", err)
	}

	state, err := newState(paths.Config, paths.Auth, key)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	if state.getCfg().Dashboard.IsEnabled() && state.getCfg().Dashboard.AuthEnabled() {
		if err := auth.DashboardCredentials(); err != nil {
			log.Fatalf("startup: %v", err)
		}
	}

	tracker := combo.NewTracker(paths.Drains)

	// Metrics are always constructed: the enabled gate is read from the live
	// config on every request, so toggling observability.metrics in config.yaml
	// takes effect on reload without a restart.
	metrics, err := observability.New(func() bool {
		cfg := state.getCfg()
		return cfg != nil && cfg.Observability.MetricsEnabled()
	}, version.Value)
	if err != nil {
		log.Fatalf("observability: %v", err)
	}
	// Tracing exports one generation span per upstream dispatch to Langfuse.
	// Every input is a live closure, so a config reload or a key saved from
	// the dashboard takes effect without a restart.
	tracer, err := tracing.New(tracing.Options{
		ServiceVersion: version.Value,
		Enabled: func() bool {
			cfg := state.getCfg()
			return cfg != nil && cfg.Observability.Langfuse.EnabledOrDefault()
		},
		Host: func() string {
			cfg := state.getCfg()
			if cfg == nil {
				return ""
			}
			return cfg.Observability.Langfuse.HostOrDefault()
		},
		Keys: func() tracing.Keys {
			return tracing.ResolveKeys(os.Getenv, state.store.Get().Langfuse)
		},
		Capture: func() bool {
			return api.CaptureGeneration(state.getCfg())
		},
	})
	if err != nil {
		log.Fatalf("tracing: %v", err)
	}
	metrics.SetTracer(tracer)

	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := metrics.Shutdown(shutdownCtx); err != nil {
			log.Printf("metrics shutdown: %v", err)
		}
		if err := tracer.Shutdown(shutdownCtx); err != nil {
			log.Printf("tracing shutdown: %v", err)
		}
	}()

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go state.watch(ctx, 2*time.Second, metrics)

	// Quota state is collected by a background syncer that polls each
	// provider's quota endpoint and, when auto_drain is enabled, pre-drains an
	// exhausted account before traffic reaches it. The syncer reuses the
	// router's provider instances, so polling and serving share one set of
	// per-account token managers.
	quotaCache := quota.NewCache()
	var responseCache cache.CacheBackend
	if startup := state.getCfg(); startup != nil && startup.Cache.EnabledOrDefault() {
		if startup.Cache.BackendOrDefault() != "memory" {
			log.Fatalf("startup: cache backend %q is not implemented", startup.Cache.BackendOrDefault())
		}
		responseCache = cache.NewLRUCache(startup.Cache.MaxItemsOrDefault())
	}
	app, runtime := newApp(state.getCfg, state.store, state.mutate, tracker, metrics, quotaCache, responseCache)
	quotaSyncer := quota.NewSyncer(quota.Options{
		Cache:   quotaCache,
		Targets: runtime.QuotaTargets(state.getCfg),
		Fetch:   runtime.QuotaFetch(state.getCfg),
		Drainer: runtime.QuotaDrainer(state.getCfg),
		Sink:    metrics,
		// Read live so a config reload applies on the next cycle.
		Interval:    func() time.Duration { return state.getCfg().Quota.ParsedInterval() },
		MaxCooldown: func() time.Duration { return state.getCfg().Quota.ParsedMaxCooldown() },
		AutoDrain:   func() bool { return state.getCfg().Quota.AutoDrainEnabled() },
	})
	if state.getCfg().Quota.IsEnabled() {
		go quotaSyncer.Run(ctx)
		log.Printf("quota polling every %s (auto-drain: %v)", state.getCfg().Quota.ParsedInterval(), state.getCfg().Quota.AutoDrainEnabled())
	}

	addr := state.getCfg().Server.Host + ":" + strconv.Itoa(state.getCfg().Server.Port)
	log.Printf("OmniGo %s listening on http://%s (config: %s)", version.Value, addr, paths.Config)
	if state.getCfg().Observability.MetricsEnabled() {
		log.Printf("metrics enabled at http://%s/actuator/metrics", addr)
	}
	srv := &http.Server{
		Addr:    addr,
		Handler: app,
	}
	applyServerTimeouts(srv, state.getCfg())

	serverErr := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		log.Fatalf("server: %v", err)
	case <-sigs:
		log.Printf("shutting down OmniGo gracefully...")
		if err := shutdownServer(srv, shutdownDrain(state.getCfg()), cancel, tracker, runtime, sigs); err != nil {
			log.Printf("shutdown error: %v", err)
		}
	}
}
