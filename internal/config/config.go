package config

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ac-kurniawan/omnigo/internal/effort"
	"github.com/ac-kurniawan/omnigo/internal/provider"
)

type Server struct {
	Host          string `yaml:"host"`
	Port          int    `yaml:"port"`
	Timeout       string `yaml:"timeout,omitempty"`
	StreamTimeout string `yaml:"stream_timeout,omitempty"`
}

func (s Server) ParsedTimeout() time.Duration {
	if s.Timeout == "" {
		return 60 * time.Second
	}
	d, err := time.ParseDuration(s.Timeout)
	if err != nil || d <= 0 {
		return 60 * time.Second
	}
	return d
}

// ParsedStreamTimeout returns the total wall-clock budget for one streamed
// generation. Unlike the request timeout, a zero budget is meaningful: it
// leaves streamed generations unbounded, so only post-first-byte silence is
// bounded (by the request timeout).
func (s Server) ParsedStreamTimeout() time.Duration {
	return parseStreamTimeout(s.StreamTimeout, 15*time.Minute)
}

// parseStreamTimeout parses a stream budget where an unset value takes the
// fallback and a negative value is rejected as invalid by Validate.
func parseStreamTimeout(value string, fallback time.Duration) time.Duration {
	if value == "" {
		return fallback
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return fallback
	}
	return d
}

type Provider struct {
	Name           string        `yaml:"name"`
	Type           string        `yaml:"type"`
	BaseURL        string        `yaml:"base_url"`
	APIKey         string        `yaml:"-"`
	Models         []string      `yaml:"models"`
	DisabledModels []string      `yaml:"disabled_models,omitempty"`
	Disabled       bool          `yaml:"disabled,omitempty"`
	Timeout        string        `yaml:"timeout,omitempty"`
	StreamTimeout  string        `yaml:"stream_timeout,omitempty"`
	MaxConcurrency int           `yaml:"max_concurrency,omitempty"`
	Quota          ProviderQuota `yaml:"quota,omitempty"`
}

// ProviderQuota holds plan allowances a provider's own quota endpoint does not
// report. Only CommandCode needs it today: its API exposes monthly spend but no
// window caps, so the 5-hour and weekly limits must come from the operator.
// The global Quota type configures the poller itself.
type ProviderQuota struct {
	MonthlyCredits float64 `yaml:"monthly_credits,omitempty"`
	FiveHourCap    float64 `yaml:"five_hour_cap,omitempty"`
	WeeklyCap      float64 `yaml:"weekly_cap,omitempty"`
}

func (p Provider) ParsedTimeout(defaultTimeout time.Duration) time.Duration {
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}
	if p.Timeout == "" {
		return defaultTimeout
	}
	d, err := time.ParseDuration(p.Timeout)
	if err != nil || d <= 0 {
		return defaultTimeout
	}
	return d
}

// ParsedStreamTimeout returns this provider's stream budget, falling back to
// the server-wide default when unset.
func (p Provider) ParsedStreamTimeout(defaultTimeout time.Duration) time.Duration {
	return parseStreamTimeout(p.StreamTimeout, defaultTimeout)
}

func (p Provider) IsModelDisabled(model string) bool {
	for _, m := range p.DisabledModels {
		if m == model {
			return true
		}
	}
	return false
}

// HasModel reports whether model is in this provider's configured catalog.
// Direct "<provider>/<model>" requests are accepted only for listed models, so
// the catalog is the allowlist rather than a display cache.
func (p Provider) HasModel(model string) bool {
	for _, m := range p.Models {
		if m == model {
			return true
		}
	}
	return false
}

// catalogFor returns a provider's full id set: active plus disabled models. A
// target naming a model that was listed and then disabled is still valid.
func (p Provider) catalogFor() []string {
	out := make([]string, 0, len(p.Models)+len(p.DisabledModels))
	for _, m := range p.Models {
		if m != "" {
			out = append(out, m)
		}
	}
	for _, m := range p.DisabledModels {
		if m != "" {
			out = append(out, m)
		}
	}
	return out
}

// hasModelFamily reports whether any id in ids is base or an effort variant of
// base (base "gemini-3.7-flash" matches "gemini-3.7-flash-low").
func hasModelFamily(ids []string, base string) bool {
	if base == "" {
		return false
	}
	for _, id := range ids {
		if effort.Base(id) == base {
			return true
		}
	}
	return false
}

// listedTarget reports whether a target's model and effort are acceptable given
// a provider's type and a catalog of its ids. It is the membership rule shared
// by Validate and PruneComboTargets so the two never disagree: a target one
// accepts is never silently dropped by the other. The callers differ only in
// scope — Validate passes active plus disabled ids, Prune passes the active
// catalog alone (a disabled model is intentionally withdrawn).
//
// The model must be a listed id. Antigravity is the one exception: it encodes
// effort in the upstream model id, so its catalog usually lists the level
// variants (gemini-3.7-flash-high) and not the plain base — a base whose family
// appears there is exactly what the picker offers.
//
// An effort is optional. When set it must be a concrete level the family
// supports, which also means a model with no reasoning profile can carry none.
func listedTarget(providerType string, catalog []string, model, level string) bool {
	listed := false
	for _, id := range catalog {
		if id == model {
			listed = true
			break
		}
	}
	if !listed && !(providerType == "antigravity" && hasModelFamily(catalog, model)) {
		return false
	}
	if level == "" {
		return true
	}
	if !effort.Level(level) {
		return false
	}
	for _, variant := range provider.EffortVariants(providerType, model, catalog) {
		if variant == level {
			return true
		}
	}
	return false
}

// removedEffortSuffix returns the effort level embedded in model when the id is
// not itself a listed model. Such an id is the old encoding (gpt-5.5-high) and
// is rejected so the operator moves the level into the target's effort field; a
// literally listed id that ends in a level token is a real upstream model.
func removedEffortSuffix(catalog []string, model string) string {
	for _, id := range catalog {
		if id == model {
			return ""
		}
	}
	_, suffix, found := effort.Split(model)
	if !found || !effort.Level(suffix) {
		return ""
	}
	return suffix
}

type ComboTarget struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	// Effort is the reasoning effort for this target. Empty means the model's
	// own default; it is never encoded in Model.
	Effort string `yaml:"effort,omitempty"`
}

type Combo struct {
	Name     string        `yaml:"name"`
	Strategy string        `yaml:"strategy"`
	Targets  []ComboTarget `yaml:"targets,omitempty"`
	DrainTTL string        `yaml:"drain_ttl,omitempty"`
	// Timeout is the total wall-clock budget for one request across every
	// target of this combo. Unset means no combo-level cap: each target keeps
	// the full per-provider timeout, which multiplies across a long chain.
	Timeout string `yaml:"timeout,omitempty"`
	// Routes are the options a smart combo chooses between. They are used
	// only by the smart strategy, which declares no Targets of its own.
	Routes []SmartRoute `yaml:"routes,omitempty"`
	// DefaultRoute names the route a smart combo falls back to when the
	// decision call fails or is not confident enough.
	DefaultRoute string `yaml:"default_route,omitempty"`
	// Decision configures the System One call a smart combo makes.
	Decision SmartDecision `yaml:"decision,omitempty"`
}

func (c Combo) ParsedDrainTTL() time.Duration {
	if c.DrainTTL == "" {
		return 60 * time.Second
	}
	d, err := time.ParseDuration(c.DrainTTL)
	if err != nil || d <= 0 {
		return 60 * time.Second
	}
	return d
}

// ParsedTimeout returns the combo-level request budget, or 0 when unset
// (uncapped at the combo level; each target still has its provider timeout).
func (c Combo) ParsedTimeout() time.Duration {
	if c.Timeout == "" {
		return 0
	}
	d, err := time.ParseDuration(c.Timeout)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

type Observability struct {
	// Metrics exposes Prometheus-format metrics at /actuator/metrics.
	// Default: disabled (nil).
	Metrics *bool `yaml:"metrics,omitempty"`
	// Langfuse exports one OTLP generation span per upstream dispatch.
	// Credentials live encrypted in auth.yaml.
	// Default: disabled.
	Langfuse Langfuse `yaml:"langfuse,omitempty"`
}

// Langfuse exports one OTLP generation span per upstream dispatch.
// Default: disabled.
type Langfuse struct {
	Enabled *bool  `yaml:"enabled,omitempty"`
	Host    string `yaml:"host,omitempty"`
	// CaptureContent includes raw prompt and completion text in the span.
	// Default: false.
	CaptureContent *bool `yaml:"capture_content,omitempty"`
}

// EnabledOrDefault reports whether tracing export is on. Default: false.
func (l Langfuse) EnabledOrDefault() bool {
	return l.Enabled != nil && *l.Enabled
}

// CaptureContentEnabled reports whether prompt/completion text is exported.
// Default: false.
func (l Langfuse) CaptureContentEnabled() bool {
	return l.CaptureContent != nil && *l.CaptureContent
}

const defaultLangfuseHost = "https://cloud.langfuse.com"

// HostOrDefault returns the Langfuse base URL without a trailing slash.
func (l Langfuse) HostOrDefault() string {
	host := strings.TrimRight(strings.TrimSpace(l.Host), "/")
	if host == "" {
		return defaultLangfuseHost
	}
	return host
}

func (l Langfuse) validate() error {
	host := l.HostOrDefault()
	u, err := url.Parse(host)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("invalid host %q", host)
	}
	return nil
}

// MetricsEnabled reports whether the metrics endpoint and recording are on.
// Default: false (when Metrics is nil or explicitly false).
func (o Observability) MetricsEnabled() bool {
	return o.Metrics != nil && *o.Metrics
}

type Dashboard struct {
	// Enabled serves the dashboard UI and its /internal/* helpers. When false
	// the whole surface answers 404 and basic auth is not applied.
	// Default: true (when Enabled is nil or explicitly true).
	Enabled *bool `yaml:"enabled,omitempty"`
	Auth    *bool `yaml:"auth,omitempty"`
}

// IsEnabled returns whether the dashboard is served.
// Default: true (when Enabled is nil or explicitly true).
func (d Dashboard) IsEnabled() bool {
	return d.Enabled == nil || *d.Enabled
}

// AuthEnabled returns whether dashboard basic auth is on.
// Default: true (when Auth is nil or explicitly true).
func (d Dashboard) AuthEnabled() bool {
	return d.Auth == nil || *d.Auth
}

type Quota struct {
	// Enabled controls background polling and live quota visibility.
	// Default: true (when Enabled is nil or explicitly true).
	Enabled *bool `yaml:"enabled,omitempty"`
	// Interval is the polling frequency. Valid: >= 1m. Default: 5m.
	Interval string `yaml:"interval,omitempty"`
	// AutoDrain controls whether exhausted quota drains the account in AccountPool.
	// Default: false (opt-in routing effect).
	AutoDrain *bool `yaml:"auto_drain,omitempty"`
	// MaxCooldown caps the duration an account can be drained. Default: 30m.
	MaxCooldown string `yaml:"max_cooldown,omitempty"`
}

// IsEnabled returns whether quota collection and visibility are active.
// Default: true.
func (q Quota) IsEnabled() bool {
	return q.Enabled == nil || *q.Enabled
}

// AutoDrainEnabled returns whether quota exhaustion causes an account drain.
// Default: false.
func (q Quota) AutoDrainEnabled() bool {
	return q.AutoDrain != nil && *q.AutoDrain
}

// ParsedInterval returns the configured interval, falling back to 5m.
func (q Quota) ParsedInterval() time.Duration {
	if q.Interval == "" {
		return 5 * time.Minute
	}
	d, err := time.ParseDuration(q.Interval)
	if err != nil || d < time.Minute {
		return 5 * time.Minute
	}
	return d
}

// ParsedMaxCooldown returns the cooldown ceiling, falling back to 30m.
func (q Quota) ParsedMaxCooldown() time.Duration {
	if q.MaxCooldown == "" {
		return 30 * time.Minute
	}
	d, err := time.ParseDuration(q.MaxCooldown)
	if err != nil || d <= 0 {
		return 30 * time.Minute
	}
	return d
}

type Config struct {
	Server        Server        `yaml:"server"`
	Dashboard     Dashboard     `yaml:"dashboard,omitempty"`
	Observability Observability `yaml:"observability,omitempty"`
	Quota         Quota         `yaml:"quota,omitempty"`
	Providers     []Provider    `yaml:"providers"`
	Combos        []Combo       `yaml:"combos"`
	Cache         *CacheConfig  `yaml:"cache,omitempty"`
	Timeout       string        `yaml:"timeout,omitempty"`
}

func (c *Config) DefaultTimeout() time.Duration {
	if c.Server.Timeout != "" {
		return c.Server.ParsedTimeout()
	}
	if c.Timeout != "" {
		d, err := time.ParseDuration(c.Timeout)
		if err == nil && d > 0 {
			return d
		}
	}
	return 60 * time.Second
}

// DefaultStreamTimeout returns the server-wide stream budget: the total
// wall-clock time one streamed generation may run before the gateway gives up
// on the upstream. Zero leaves streams unbounded.
func (c *Config) DefaultStreamTimeout() time.Duration {
	return c.Server.ParsedStreamTimeout()
}

// Timeouts are the server-wide defaults a provider inherits.
type Timeouts struct {
	Request time.Duration
	Stream  time.Duration
}

// Timeouts resolves the configured server defaults.
func (c *Config) Timeouts() Timeouts {
	return Timeouts{Request: c.DefaultTimeout(), Stream: c.DefaultStreamTimeout()}
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, errEmptyConfig
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var validTypes = map[string]bool{"openai": true, "antigravity": true, "codex": true, "muse": true, "codebuddy": true, "codebuddy-cn": true, "codebuddy-intl": true, "opencode": true, "commandcode": true}
var validStrategies = map[string]bool{"priority": true, "fill-first": true, "reliable": true, "round-robin": true, StrategySmart: true}

func (c *Config) Validate() error {
	if c.Observability.Langfuse.EnabledOrDefault() {
		if err := c.Observability.Langfuse.validate(); err != nil {
			return fmt.Errorf("observability.langfuse: %w", err)
		}
	}
	if c.Cache != nil {
		if err := c.Cache.Validate(); err != nil {
			return fmt.Errorf("cache: %w", err)
		}
	}
	if c.Server.StreamTimeout != "" {
		if err := validateStreamTimeout(c.Server.StreamTimeout); err != nil {
			return fmt.Errorf("server: %w", err)
		}
	}
	if c.Server.Timeout != "" {
		d, err := time.ParseDuration(c.Server.Timeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("server: invalid timeout %q", c.Server.Timeout)
		}
	}
	if c.Timeout != "" {
		d, err := time.ParseDuration(c.Timeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("invalid timeout %q", c.Timeout)
		}
	}
	seenProvider := map[string]bool{}
	providers := map[string]Provider{}
	for _, p := range c.Providers {
		if p.Name == "" {
			return fmt.Errorf("provider: name is required")
		}
		if seenProvider[p.Name] {
			return fmt.Errorf("provider %q: duplicate name", p.Name)
		}
		seenProvider[p.Name] = true
		if !validTypes[p.Type] {
			return fmt.Errorf("provider %q: unknown type %q", p.Name, p.Type)
		}
		for _, m := range p.Models {
			if m == "" {
				return fmt.Errorf("provider %q: model name is required", p.Name)
			}
		}
		providers[p.Name] = p
		if p.Timeout != "" {
			d, err := time.ParseDuration(p.Timeout)
			if err != nil || d <= 0 {
				return fmt.Errorf("provider %q: invalid timeout %q", p.Name, p.Timeout)
			}
		}
		if p.StreamTimeout != "" {
			if err := validateStreamTimeout(p.StreamTimeout); err != nil {
				return fmt.Errorf("provider %q: %w", p.Name, err)
			}
		}
		if p.MaxConcurrency < 0 {
			return fmt.Errorf("provider %q: invalid max_concurrency %d", p.Name, p.MaxConcurrency)
		}
	}
	seenCombo := map[string]bool{}
	for _, cb := range c.Combos {
		if cb.Name == "" {
			return fmt.Errorf("combo: name is required")
		}
		if seenCombo[cb.Name] {
			return fmt.Errorf("combo %q: duplicate name", cb.Name)
		}
		seenCombo[cb.Name] = true
		if !validStrategies[cb.Strategy] {
			return fmt.Errorf("combo %q: unknown strategy %q", cb.Name, cb.Strategy)
		}
		if cb.DrainTTL != "" {
			d, err := time.ParseDuration(cb.DrainTTL)
			if err != nil || d <= 0 {
				return fmt.Errorf("combo %q: invalid drain_ttl %q", cb.Name, cb.DrainTTL)
			}
		}
		if cb.Timeout != "" {
			d, err := time.ParseDuration(cb.Timeout)
			if err != nil || d <= 0 {
				return fmt.Errorf("combo %q: invalid timeout %q", cb.Name, cb.Timeout)
			}
		}
		if len(cb.Targets) == 0 && !cb.IsSmart() {
			return fmt.Errorf("combo %q: at least one target is required", cb.Name)
		}
		if cb.IsSmart() {
			// A smart combo owns no chain of its own: it chooses a route, and
			// the destination combo owns the failover.
			if err := cb.validateSmart(c, providers); err != nil {
				return err
			}
			continue
		}
		if len(cb.Routes) > 0 {
			return fmt.Errorf("combo %q: a non-smart combo must not declare routes", cb.Name)
		}
		seenTarget := map[string]bool{}
		for _, t := range cb.Targets {
			key := t.Provider + "\x00" + t.Model + "\x00" + t.Effort
			if seenTarget[key] {
				if t.Effort != "" {
					return fmt.Errorf("combo %q: duplicate target %s/%s at effort %q", cb.Name, t.Provider, t.Model, t.Effort)
				}
				return fmt.Errorf("combo %q: duplicate target %s/%s", cb.Name, t.Provider, t.Model)
			}
			seenTarget[key] = true
			if t.Provider == "" || t.Model == "" {
				return fmt.Errorf("combo %q: target provider and model are required", cb.Name)
			}
			p, ok := providers[t.Provider]
			if !ok {
				return fmt.Errorf("combo %q: unknown provider %q", cb.Name, t.Provider)
			}
			catalog := p.catalogFor()
			// An empty catalog has not been fetched yet, so it cannot reject a
			// reference. Once it has entries, the model must be listed and the
			// effort must be one that family supports. This is the same rule
			// PruneComboTargets applies, so a stored target is never silently
			// dropped on the next catalog refresh.
			if len(catalog) == 0 {
				continue
			}
			if level := removedEffortSuffix(catalog, t.Model); level != "" {
				return fmt.Errorf("combo %q: target %s/%s uses removed effort suffix %q; store model %q with effort %q instead", cb.Name, t.Provider, t.Model, level, effort.Base(t.Model), level)
			}
			if !listedTarget(p.Type, catalog, t.Model, t.Effort) {
				return fmt.Errorf("combo %q: provider %q has no model %q at effort %q", cb.Name, t.Provider, t.Model, t.Effort)
			}
		}
	}
	if c.Quota.Interval != "" {
		d, err := time.ParseDuration(c.Quota.Interval)
		if err != nil {
			return fmt.Errorf("quota: invalid interval %q: %w", c.Quota.Interval, err)
		}
		if d < time.Minute {
			return fmt.Errorf("quota: interval %q below minimum 1m", c.Quota.Interval)
		}
	}
	if c.Quota.MaxCooldown != "" {
		d, err := time.ParseDuration(c.Quota.MaxCooldown)
		if err != nil || d <= 0 {
			return fmt.Errorf("quota: invalid max_cooldown %q", c.Quota.MaxCooldown)
		}
	}
	return nil
}

// validateStreamTimeout accepts any non-negative duration: zero is the explicit
// opt-out from bounding a streamed generation.
func validateStreamTimeout(value string) error {
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return fmt.Errorf("invalid stream_timeout %q", value)
	}
	return nil
}
