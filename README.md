# OmniGo

An AI gateway built in Go. It proxies an OpenAI-compatible API across multiple
providers, routes through user-defined combos, and manages provider credentials
and gateway client keys.

Performance and simplicity are the point.

![OmniGo dashboard — providers, combos, and client keys](./assets/screenshots/dashboard.png)

| Vision        | What it means                                          |
| ------------- | ------------------------------------------------------ |
| **Fast**        | In-memory routing, no database, SSE passthrough        |
| **Simple**      | One binary; stdlib plus `yaml.v3` and the OpenTelemetry SDK |
| **Pluggable**   | Providers implement a unified `Provider` interface     |
| **Configurable**| Everything lives in two YAML files, hot-reloaded       |

## Features

- **Multi-provider**
  - `openai` — any OpenAI-compatible endpoint (OpenAI, OpenRouter, Groq,
    Ollama, …) with a Bearer API key.
  - `antigravity` — Google *Gemini Code Assist* via OAuth2 (auth-code flow,
    automatic token refresh, OpenAI↔Gemini translation).
  - Antigravity keeps tool parameter names (including `pattern` and `format`)
    while removing `required` entries that do not name a defined property.
  - `codex` — ChatGPT Codex via OAuth2 with PKCE and automatic rotating-token
    refresh, translating the Responses SSE API to OpenAI chat completions.
  - Models are fetched from each provider's live or official catalog and cached;
    Codex retains a conservative static fallback when its catalog is unavailable.
- **API key management** — issue client keys (`ak-…`) to access the gateway.
- **Combo management** — route one model name across a fallback chain with
  `priority` or `fill-first` strategy, or let a System One model pick the
  destination per request with the `smart` strategy.
- **Model connection test** — ping any provider and report status/latency.
- **HTMX dashboard** — manage providers, combos, keys, and OAuth logins.
- **Observability** — optional OpenTelemetry metrics (HTTP duration,
  time-to-first-byte, in-flight requests, provider/combo outcomes) exposed in
  Prometheus format at `/actuator/metrics`, and optional per-generation
  tracing exported to Langfuse over OTLP. Both disabled by default.

## Quick Start

### Binary

```bash
# Build and run directly (auto-initializes ~/.config/omnigo/config.yaml on first launch)
go build -o omnigo .
./omnigo

# Or run with live reload during dev
air
```

The version shown in the dashboard header, `-version`, and `/health` comes from
the Git tag stamped into the binary at build time. Release binaries and images
are stamped automatically; a plain `go build` reports `dev`, and
`go install github.com/ac-kurniawan/omnigo@v0.8.5` reports the installed module
version.

### Docker & Docker Compose

```bash
# Using Docker Compose
docker compose up -d

# Or using Docker directly
docker run -d \
  --name omnigo \
  -p 8080:8080 \
  -v ~/.config/omnigo:/home/omnigo/.config/omnigo \
  ghcr.io/ac-kurniawan/omnigo:latest
```

Dashboard: `http://localhost:8080` (HTTP Basic Auth via `OMNIGO_DASH_USER` / `OMNIGO_DASH_PASS`; required when `dashboard.auth` is on, which is the default. There is no built-in account. Serve with `dashboard.enabled`, default `true`) · API: `http://localhost:8080/v1`

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer ak-…" \
  -d '{"model":"auto","messages":[{"role":"user","content":"Hello!"}]}'
```

## Configuration & Storage

OmniGo stores its configuration files under **`~/.config/omnigo/`** (or `%APPDATA%\omnigo` on Windows):

| File | Location | Description |
| ---- | -------- | ----------- |
| `config.yaml` | `~/.config/omnigo/config.yaml` | Plaintext. Providers, combos, and cached model list. Auto-seeded if missing. |
| `auth.yaml` | `~/.config/omnigo/auth.yaml` | Encrypted at rest (AES-256-GCM). Provider credentials and gateway client keys. |
| `.secret.key` | `~/.config/omnigo/.secret.key` | 32-byte encryption key (auto-generated if unset). |

You can override the directory or individual files via CLI flags or environment variables:
- `-dir <path>` or `OMNIGO_CONFIG_DIR=<path>`
- `-config <path>`, `-auth <path>`, `-key <path>`
- `-env <path>` (default `.env`). Read before anything else, so it can set `OMNIGO_CONFIG_DIR`. A missing file is ignored.

Copy `.env.example` to `.env` to get started; `.env` is gitignored. A variable already set in the real environment always wins over the file, so container and systemd deploys can omit it.

### Timeouts

Two knobs bound every upstream call, and both are hot-reloaded:

```yaml
server:
  timeout: 60s          # default 60s
  stream_timeout: 15m   # default 15m; 0 = no total bound; shutdown drain caps at 30m
```

- `timeout` bounds how long the gateway waits on a provider. A buffered call is
  capped end to end; a streamed generation is capped per silence once bytes
  flow, so a long answer is not killed mid-flight. Silence before the first
  byte is prefill, not a stall: it is bounded by `stream_timeout`, not by
  `timeout`, so a large prompt's slow first token survives. Sixty seconds is
  short enough that a stalled generation fails over before the client gives
  up. Server keep-alive stays a fixed 120s, independent of this
  value. The HTTP server also caps how long a client may spend sending the
  request body (60s); that bound is not this setting.
- `stream_timeout` caps the total wall-clock time of one streamed generation,
  time to first byte included. Silence alone cannot end a stream that keeps
  trickling bytes; this budget can. `0` (or `0s`) disables it, leaving only
  post-first-byte silence bounded by `timeout` — a streamed generation that
  never sends a first byte then hangs until the client gives up. A restart
  does not ignore this budget:
  on SIGTERM the process drains in-flight streams for `stream_timeout`, and
  never longer than 30 minutes. `0` and any value above 30m both stop at that
  hard cap, so a hung generation cannot hold the process open. Response writes
  have no separate server write timeout; one shorter than this budget would
  cut a healthy generation.

Both take a per-provider override (`providers[].timeout`,
`providers[].stream_timeout`), which wins over the server value. Time to
first byte is capped by `timeout` for buffered calls and by `stream_timeout`
for streams.

### Combo chain budget

A combo tries its targets one after another, and each target gets the full
per-provider `timeout`. On a long chain that multiplies: four targets that each
stall for 60s hold the request for four minutes, and the client gives up before
the last target is ever tried. A target silent before its first byte can hold
for up to `stream_timeout` instead (prefill is bounded by the budget, not by
`timeout`), so the chain budget matters more on long chains.

`combos[].timeout` caps the whole chain instead. The budget is split evenly
across the targets still to be tried, so one stalled target spends only its
share and the next target still gets a deadline. When the budget runs out the
gateway answers `504` with `Retry-After` rather than waiting for the client to
time out. Unset leaves the chain uncapped, which is the previous behaviour.

```yaml
combos:
  - name: coding
    strategy: reliable
    timeout: 120s   # whole chain; each target gets an equal slice
    targets:
      - { provider: primary, model: gpt-5 }
      - { provider: backup, model: claude }
```

With a 120s budget and three targets, each gets about 40s. A target that fails
fast returns its unused time to the targets behind it.

### Reasoning effort per target

A target carries its reasoning effort beside the model, never inside its id:

```yaml
combos:
  - name: coding
    strategy: priority
    targets:
      - { provider: agy, model: gemini-3.7-flash, effort: high }
      - { provider: openai-main, model: gpt-5, effort: medium }
      - { provider: backup, model: claude }        # effort omitted = model default
```

The gateway encodes it per provider: Codex, OpenAI, opencode and commandcode
send it in the request body (`reasoning.effort` / `reasoning_effort`, or
`output_config.effort` on opencode's Anthropic-messages path), Antigravity
appends it to the upstream model id (`gemini-3.7-flash-high`). A target's effort
wins over a client-sent effort for the same reason the target's model wins. The
dashboard picker offers a model's levels as a dropdown, and `/v1/models` reports
them as `capabilities.reasoning_efforts`.

An id that still ends in an effort level (`gpt-5.5-high`) is rejected with an
error naming the base and the level, because the old encoding is ambiguous: a
real upstream id such as `gpt-oss-120b-medium` also ends in one. Re-pick the
target in the dashboard or move the level into `effort`.

### Smart routing (System One)

A combo with `strategy: smart` asks a TypeSafe **System One** model which
route fits the request, then dispatches to that route's destination. System One
models are decision models: they answer typed questions and never generate the
reply themselves. [Jev](https://typesafe.ai) is TypeSafe's flagship System One
model and the first one, but every System One model is served by the same
endpoint, so any model the account can use may be named here.

A smart combo declares no target chain of its own. Each route names a
destination, which is either another combo or a `provider/model` pair, and the
destination combo owns the failover. That keeps the routing decision in one
place and the fallback behaviour where it already lives.

```yaml
combos:
  - name: combo/smart
    strategy: smart
    default_route: flash   # used when the model cannot decide
    routes:
      - name: flash
        criteria: A short factual question
        destination: combo/flash        # a combo name, or provider/model
      - name: pro
        criteria: A hard engineering task
        destination: combo/pro
    decision:
      model: jev-latest      # any System One model id or alias; blank = jev-latest
      mode: choice           # choice, or fanout
      question: Which route should handle this request?
      min_confidence: "0.5"  # below this, the default route is used
      timeout: 4s            # blank = 4s
      # base_url: https://api.typesafe.ai   # blank = the public API
      # weights:                # fanout only; blank = 1.0 for every route
      #   flash: 1.0
      #   pro: 1.2
```

The route `criteria` is the text the model judges the request against, and it
is also the option label the model answers with, so it should describe when
that route is the right one. The destination is never sent to the model.

Two decision modes are available:

- `choice` asks one question whose options are the routes, and the model
  names the winner. One call, one answer.
- `fanout` asks one question per route in a single call, and OmniGo combines
  the answers: each route's probability is scaled by its `weights` entry and
  the highest weighted score wins. Use it when a route's importance should be
  tunable without rewording the criteria.

The gateway reads the API key from `TYPESAFE_API_KEY` in its environment. The
decision is **fail-open**: if the key is missing, the model is unreachable, the
answer is not one of the routes, or the confidence is below
`decision.min_confidence`, the `default_route` is used instead and the request
still succeeds. Nothing about the smart router can fail a request on its own.

Only the last user message is sent to the model, which keeps the input small:
System One models bill input tokens only, and output tokens are free. The
decision is made per request, with no caching.

A route may only target a plain combo: a smart combo cannot point at another
smart combo, so the routing is one level deep.

The dashboard's **List** button next to the decision model reads the models
the account can use from the gateway (`GET /system-one/models`), so a model can
be picked without leaving the dashboard.

### Dashboard (optional)

The dashboard is served by default. Set `dashboard.enabled: false` in
`config.yaml` to turn it off: the UI, its static assets, and the `/internal/*`
helpers then answer `404`, and basic auth is not applied. The toggle is
hot-reloaded, and `/v1/*`, `/health`, and `/actuator/metrics` are unaffected.
Use it when the management UI should not be reachable where the gateway runs.

```yaml
dashboard:
  enabled: false
```

### Quota (optional)

OmniGo polls each provider's quota endpoint in the background and shows
per-account quota in the dashboard, on the provider's account cards. OpenCode
Go providers poll the documented `/v1/usage` meters (5-hour, weekly, monthly);
a Zen PAYG wallet balance has no API-key endpoint and is not shown. OpenCode
serves from one configured credential, so its quota is display-only:
`auto_drain` never parks it, because there is no account pool to drain from.

```yaml
quota:
  enabled: true      # default: true
  interval: 5m       # default: 5m, minimum 1m
  auto_drain: false  # default: false
  max_cooldown: 30m  # default: 30m
```

- **`enabled`** turns background polling on or off. While off, no quota
  requests are made and the dashboard shows no quota badges.
- **`interval`** is the polling period. It has a minimum of `1m`: polling
  faster than that would add the upstream pressure the quota data exists to
  avoid. Each cycle is jittered so pooled accounts do not poll in lockstep, and
  an account that keeps failing is retried with backoff.
- **`auto_drain`** is opt-in. When true, an exhausted account is cooled in the
  account pool *before* a request fails, so a combo skips it on the next
  attempt. Draining is per account, so the provider and its combo targets stay
  routable through any remaining healthy accounts. Off by default, so enabling
  quota polling changes no routing behaviour.
- **`max_cooldown`** caps how long a quota drain lasts. Upstream can report a
  reset days away (Codex's secondary window is seven days); the cap keeps a
  stale or misreported value from parking a healthy account indefinitely.

Three rules keep quota from removing capacity it should not:

1. A failed or unparseable quota read is reported as **unavailable** and never
   drains an account. Only an explicit upstream exhaustion signal drains.
2. Codex exhaustion follows `rate_limit.allowed`/`limit_reached`, **not**
   `used_percent`. An account can serve normally with a window at 100%.
   OpenCode Go follows the same rule on its `rate-limited` meter status.
3. Antigravity reports one bucket per model; a bucket at zero remaining with no
   reset time is treated as unknown rather than drained for an arbitrary
   period.

Quota data is held in memory only and never written to disk. Quota endpoints
are private upstream interfaces and may change without notice; when they do,
the affected account reports **unavailable**.

### Metrics (optional)

Set `observability.metrics: true` in `config.yaml` to expose Prometheus-format
metrics at `/actuator/metrics` (no authentication, like `/health`). The toggle
is hot-reloaded: enabling or disabling it takes effect without a restart, and
while disabled the endpoint answers `404`.

```bash
curl http://localhost:8080/actuator/metrics
```

Recorded series:

| Metric | Type | Labels |
| ------ | ---- | ------ |
| `http_server_request_duration_seconds` | histogram | `http_route`, `http_request_method`, `http_response_status_code`, `api_key_id` |
| `http_server_request_time_to_first_byte_seconds` | histogram | `http_route`, `http_request_method`, `api_key_id` |
| `http_server_active_requests` | up/down counter | `http_request_method` |
| `omnigo_provider_requests_total` | counter | `gen_ai_system`, `gen_ai_request_model`, `result`, `api_key_id` |
| `omnigo_tokens_total` | counter | `gen_ai_system`, `gen_ai_request_model`, `account`, `api_key_id`, `omnigo_combo_name`, `omnigo_token_kind` |
| `omnigo_combo_attempts_total` | counter | `omnigo_combo_name`, `result`, `api_key_id` |
| `omnigo_smart_decisions_total` | counter | `omnigo_combo_name`, `omnigo_smart_route`, `result`, `api_key_id` |
| `omnigo_config_reloads_total` | counter | `result` |
| `omnigo_provider_quota_remaining_ratio` | gauge | `gen_ai_system`, `account`, `window` |
| `omnigo_provider_quota_status` | gauge | `gen_ai_system`, `account` |

The process's own runtime series come from the standard Prometheus Go and
process collectors, so memory, CPU, and garbage collection are on the same
scrape:

| Metric | Type | Meaning |
| ------ | ---- | ------- |
| `go_memstats_alloc_bytes`, `go_memstats_heap_*`, `go_memstats_stack_*`, `go_memstats_sys_bytes` | gauge | Heap, stack, and total memory in use |
| `go_memstats_alloc_bytes_total`, `go_memstats_mallocs_total`, `go_memstats_frees_total` | counter | Allocation volume and count |
| `go_gc_duration_seconds` | summary | Garbage collection pause quantiles |
| `go_memstats_last_gc_time_seconds`, `go_memstats_next_gc_bytes` | gauge | Last collection time and the next collection target |
| `go_goroutines` | gauge | Live goroutines |
| `process_cpu_seconds_total` | counter | CPU time consumed, in seconds |
| `process_resident_memory_bytes`, `process_virtual_memory_bytes` | gauge | Process memory as the OS reports it |
| `process_max_fds`, `process_open_fds` | gauge | File descriptor limit and usage |

Every label is bounded, because a client able to mint one label value per
request can grow series without limit:

- `http_route` comes from the mux pattern; unmatched requests collapse to
  `unmatched`, so a request path is never a label.
- `http_request_method` is limited to the standard methods; anything else
  becomes `other`.
- `gen_ai_request_model` is the model id that was dispatched. A request for a
  model that is not configured never reaches a provider, so it creates no
  series. An id longer than 64 characters keeps a prefix plus a short digest,
  so two long ids do not share a series. Punctuation such as `/` and `+` is
  kept: collapsing it would merge unrelated models.
- `result` is a fixed set (`success`, `failure`, `client_abort`,
  `upstream_stall`, `backpressure`, `rate_limited`, `stream_failed`,
  `upstream_error`, `unavailable`).
- `api_key_id` is the id of the gateway client key that authenticated the
  request, as listed in the dashboard's **API Keys** panel: group by it to
  attribute traffic, errors, and latency to a key. It is the short public
  identifier, never the key material or its hash. Requests with no validated
  key (dashboard, health, scrapes, rejected 401s) report `none`, and an id
  outside the identifier alphabet reports `other`; a client-supplied key never
  becomes a label. `http_server_active_requests` has no `api_key_id`: it is
  incremented before authentication runs.
- `account` is a provider credential identity, not a client-supplied value, so
  its cardinality is bounded by the number of configured accounts. Characters
  outside the Prometheus identifier alphabet are replaced (`@` becomes `_at_`),
  and an identity longer than 64 characters is truncated with a short digest
  suffix so distinct accounts never collapse into one series.
- `window` is a quota window name: `primary`/`secondary` for Codex, or a model
  id for Antigravity. A sample with no window records only the status gauge.
- `omnigo_token_kind` is a fixed set: `input`, `output`, `cached`,
  `cache_creation`, `reasoning`. A kind the response did not report is absent,
  not zero.

#### Token totals

`omnigo_tokens_total` is a cumulative counter. A period is
`increase(omnigo_tokens_total[1h])` (or any other range) in Prometheus; the
gateway does not keep its own buckets.

Codex and Antigravity report a sample after a completed response that carried
usage. OpenAI-compatible providers are not counted: their body is forwarded
unchanged. A response with no usage object is dropped, and a failed attempt
that never completed is dropped too. A combo that fails over counts every
upstream that completed and reported usage, not only the one the client kept.

`cached` and `cache_creation` are slices of `input`, and `reasoning` is a
slice of `output`. They are recorded beside those totals, not subtracted, so
summing every kind double-counts. Antigravity reports only `input` and
`output`. A direct call uses `omnigo_combo_name="none"`.

#### Quota metrics

The three `omnigo_provider_quota_*` gauges report per-account quota for the
Codex and Antigravity OAuth providers. They are recorded only when background
polling is active (see [Quota](#quota-optional) below).

- `remaining_ratio` is the fraction of the window still available (`1` is
  full, `0` is empty).
- `status` is `1` available, `0` exhausted, `-1` unavailable. `unavailable`
  means the quota read failed or could not be parsed; it is display-only and
  never drains an account.
- `resets_in_seconds` is the countdown to the window reset.

For Codex, a window at `used_percent: 100` is **not** exhaustion: upstream
reports `rate_limit.allowed`/`limit_reached` separately, and an account can
keep serving at 100% of a window. `status` follows those explicit signals.

A reference template is available at [`config.example.yaml`](./config.example.yaml).

### Tracing (optional)

OmniGo can export one **generation** per upstream dispatch to a
[Langfuse](https://langfuse.com) project over OTLP. A generation answers what
metrics cannot: which provider and model served the request, how many tokens it
consumed, how long it took, whether an attempt failed over, and — opt-in — what
was actually said.

```yaml
observability:
  langfuse:
    enabled: true                        # default: false
    host: https://cloud.langfuse.com     # default: cloud; self-hosted: http://localhost:3000
    capture_content: false               # default: false
```

The two switches are hot-reloaded: enabling, disabling, or flipping content
capture takes effect on the next dispatch without a restart.

**Keys are never in `config.yaml`.** Save the project's public and secret key
on the dashboard's **Settings** tab; they are encrypted into `auth.yaml`
alongside provider credentials. Saving a new key pair rebuilds the exporter on
the next request, so no restart is needed. The keys themselves are never
logged, never written to a span, and never returned by the UI (stored values
render as `********`).

For deployments that cannot reach the dashboard, set the pair in the
environment instead:

```bash
LANGFUSE_PUBLIC_KEY=pk-lf-... LANGFUSE_SECRET_KEY=sk-lf-... ./omnigo
```

A complete environment pair takes precedence over the stored pair, so an
operator who sets it overrides what the dashboard saved. A **partial** pair
(only one variable set) is ignored and the stored pair is used: exporting with
half of each would authenticate as garbage. Set both or neither.

#### What is exported

Each request produces a `http.request` span, and each dispatch that reached a
provider produces a child generation span named `<operation>.<model>`:

| Attribute | Value |
| --------- | ----- |
| `langfuse.observation.type` | `generation` |
| `gen_ai.request.model` | the model id that was dispatched |
| `gen_ai.system` | the configured provider name, as written in `config.yaml` |
| `gen_ai.usage.input_tokens` / `output_tokens` | reported counts, omitted when zero |
| `gen_ai.usage.cache_read.input_tokens` / `cache_creation.input_tokens` / `reasoning_tokens` | omitted unless non-zero |
| `langfuse.observation.model.parameters` | `temperature`, `max_tokens`, `stream` |
| `langfuse.observation.level` / `status_message` | `ERROR` unless the attempt succeeded, plus the bounded result label |
| `langfuse.trace.metadata.omnigo_combo` / `omnigo_account` / `omnigo_result` | routing and outcome |

The request span carries `http.route`, `http.response.status_code`, and — once
the gateway key has been validated — `langfuse.user.id` set to the client key
id (the same short identifier the API Keys panel shows). Inbound W3C
`traceparent` is honoured, so a caller's trace continues through the gateway.

An attempt that never reached a provider (unknown provider, disabled model)
records no generation. A combo that fails over records one generation per
attempt that actually dispatched.

#### Content capture

`capture_content: true` adds the request body and the assistant reply to the
span. Use it deliberately: **message text leaves this process and is stored by
Langfuse.**

When enabled, captured values pass through the same redactor that guards
client-facing errors (credential-shaped `key=value`, URL userinfo, Bearer
tokens, `sk-` prefixes) and are capped at 64 KiB each. There is no PII
detection beyond that, and the capture includes tool calls and model
parameters — if your prompts carry personal data, leave it off. Token counts,
latency, provider, and model are exported either way. Both buffered JSON and
streamed SSE replies decode to an assistant message, so the stored generation
reads as a conversation turn rather than raw frames. With capture off, no input
or output attribute is set at all.

### Codex OAuth setup

1. Add a provider with `type: codex` in `config.yaml` or choose **codex** in the dashboard's provider form. No API key is required.
2. Open the provider's **Connect ChatGPT** dialog and click **Open ChatGPT Sign-In**. Complete authorization in the same browser.
3. The browser redirects to `http://localhost:1455/auth/callback`. If nothing is listening there, copy the complete URL from the address bar and paste it into the dashboard dialog. OmniGo exchanges the code and stores the credentials encrypted; do not edit `auth.yaml` manually.
4. Click **Refresh** to cache the current official Codex model catalog, then **Test**. Use a direct model such as `codex-main/gpt-6-astra`, `codex-main/gpt-6-sol`, `codex-main/gpt-6-luna`, or `codex-main/gpt-6.1-sol`, or add it to a combo.

The loopback redirect targets the machine running the browser, so a dashboard on a remote server still uses the paste workflow. Run the browser locally and paste the callback into the remote dashboard over a trusted HTTPS connection. Browser-based device authorization is not supported. Datacenter IPs may also be rejected by OpenAI during token exchange; if that occurs, run OmniGo on a network OpenAI accepts. If a rotating refresh token is expired, revoked, reused, or otherwise rejected permanently, OmniGo stops retrying it and reports that re-authentication is required. Use **Connect ChatGPT** again to replace the credentials and resume requests; repeated use of an old refresh token cannot recover the session.

Codex inference and model catalog endpoints are private upstream interfaces and may change without notice. OmniGo sanitizes upstream errors and keeps its bundled model fallback when catalog discovery fails or returns malformed data. Codex quota responses can include five-hour and seven-day reset windows; combo strategies mark only the exhausted provider/model target as drained until a bounded cooldown expires, then automatically retry it.

## How it works

```
Client → /v1/chat/completions
  → auth middleware (Bearer ak-… vs stored hash)
  → model resolves to a combo name or a <provider>/<model>
  → combo engine tries targets in order until one succeeds
  → provider forwards / translates the request, streams SSE back
```

- `model: auto` (a combo) → routes across its target chain.
- `model: openai-main/gpt-4o` (direct) → dispatches straight to that provider.

## Architecture

See [`AGENTS.md`](./AGENTS.md) for the project map, conventions, and rules.
The full design and the TDD implementation plan live under `docs/superpowers/`.

## License

MIT

### Configurable Caching Layer

OmniGo includes a high-performance, deterministic exact-match cache layer designed to eliminate redundant LLM token costs and cut latency without sacrificing output quality or introducing response looping.

#### Guarantees & Architecture:
- **Zero-Loop Exact Match:** Computes deterministic SHA-256 hashes across complete prompt histories, preventing repetitive agent turn loops.
- **Strict Tenant Isolation:** Every cache key cryptographically incorporates the authenticated client/tenant ID (`omnigo:cache:{tenant_id}:{hash}`) to prevent cross-tenant response leakage (mitigating CacheProbe side-channel vulnerabilities).
- **Default-Deny Posture:** Caching is strictly **disabled by default** (`enabled: false`).
- **Automatic Bypass Rules:** Automatically bypasses cache on stochastic requests (`temperature > 0`), tool calling / function schemas, historical tool messages, or client `Cache-Control: no-cache` directives.
- **Pluggable Backends:** Supports an in-memory bounded LRU (protecting OmniGo's <15 MiB RAM baseline) and external Redis/Valkey for distributed setups.

#### Configuration Example (`config.yaml`):

```yaml
cache:
  enabled: true             # Default: false (strictly opt-in)
  backend: "memory"         # "memory" (bounded LRU) or "redis"
  ttl: "1h"                 # Duration string (e.g., 30m, 1h, 24h)
  max_items: 1000           # In-memory LRU capacity ceiling
  redis_url: ""             # Required if backend is "redis" (e.g. redis://localhost:6379/0)
```

#### Environment Variables:
- `OMNIGO_CACHE_ENABLED`: `true` / `false`
- `OMNIGO_CACHE_BACKEND`: `memory` / `redis`
- `OMNIGO_CACHE_TTL`: `1h`
- `OMNIGO_CACHE_MAX_ITEMS`: `1000`
- `OMNIGO_CACHE_REDIS_URL`: connection string for Redis/Valkey

