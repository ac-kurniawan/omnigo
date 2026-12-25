package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/provider"
	"github.com/ac-kurniawan/omnigo/internal/quota"
)

var _ provider.QuotaFetcher = (*Provider)(nil)

// Window lengths OpenCode paces the Go allowance with. The usage endpoint
// reports exact resets, so these only drive the dashboard label.
const (
	fiveHourMinutes = 300
	weeklyMinutes   = 10080
	monthlyMinutes  = 43200
)

// maxUsageBytes bounds the usage response so a hostile or broken upstream
// cannot exhaust memory through the quota poller.
const maxUsageBytes = 1 << 20

// usageMeter is one window of GET /v1/usage. percent is the used share of
// that window's own allowance; status "rate-limited" means Go refuses
// requests until resetsAt.
type usageMeter struct {
	Status string `json:"status"`
	// Percent is a pointer so a meter that omits it is distinguishable from a
	// genuine 0% reading; validateMeters rejects the former.
	Percent  *float64 `json:"percent"`
	ResetsAt string   `json:"resetsAt"`
}

type usageMeters struct {
	Rolling usageMeter `json:"rolling"`
	Weekly  usageMeter `json:"weekly"`
	Monthly usageMeter `json:"monthly"`
}

// usagePayload is the /v1/usage body: one meter for each Go limit.
type usagePayload struct {
	Usage usageMeters `json:"usage"`
}

// usageURLFor derives the Go usage endpoint from the configured base URL.
// The documented surface is /inference/go/v1/usage; the Zen-mounted Go API
// serves the same meters at /zen/go/v1/usage, which is also where a plain
// Zen base URL lands. Anything else keeps the provider's own root so a
// self-hosted OpenAI-compatible base is never probed at opencode.ai.
func usageURLFor(baseURL string) string {
	if strings.Contains(baseURL, "/inference/go") {
		return goRoot(baseURL) + "/v1/usage"
	}
	if strings.Contains(baseURL, "/zen/go/v1") {
		return strings.TrimRight(baseURL, "/") + "/usage"
	}
	if strings.Contains(baseURL, "/zen/") {
		// Trim through /zen so a /zen/v1 base reaches the Go meters.
		return baseURL[:strings.Index(baseURL, "/zen/")+len("/zen")] + "/go/v1/usage"
	}
	return strings.TrimRight(baseURL, "/") + "/v1/usage"
}

// FetchQuota reports OpenCode Go usage for one credential.
//
// Every window is measured directly: the usage endpoint returns each meter's
// used percent and reset, so nothing is inferred from configuration. A Zen
// PAYG key has no API-key balance endpoint (the wallet balance is console
// cookie-only), so its Go meters read as whatever the endpoint returns; a
// workspace without Go answers with an error, which lands as unavailable.
//
// Exhaustion is keyed strictly on the upstream's rate-limited signal. A meter
// at percent 100 with status ok still serves in Codex's observed shape, so
// it must not drain. Every failure is a plain error and StatusUnavailable —
// never provider.NewHTTPStatusError — so a quota read can never drain.
func (p *Provider) FetchQuota(ctx context.Context, account provider.Credentials) (quota.AccountSnapshot, error) {
	snapshot := quota.AccountSnapshot{
		Provider:   p.name,
		Identity:   account.Identity(),
		AccountID:  account.AccountID,
		Email:      account.Email,
		ObservedAt: time.Now(),
	}

	key := account.APIKey
	if key == "" {
		key = account.AccessToken
	}
	if key == "" {
		return quotaUnavailable(snapshot, "no api key configured", fmt.Errorf("opencode: no credentials"))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, usageURLFor(p.baseURL), nil)
	if err != nil {
		return quotaUnavailable(snapshot, "invalid usage endpoint", fmt.Errorf("opencode: create usage request: %w", err))
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", customUserAgent)

	resp, err := p.client.Do(req)
	if err != nil {
		return quotaUnavailable(snapshot, "upstream unreachable", fmt.Errorf("opencode: usage request failed: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		reason := fmt.Sprintf("upstream status %d", resp.StatusCode)
		return quotaUnavailable(snapshot, reason, fmt.Errorf("opencode: quota %s", reason))
	}

	var payload usagePayload
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxUsageBytes)).Decode(&payload); err != nil {
		return quotaUnavailable(snapshot, "invalid usage response", fmt.Errorf("opencode: decode usage response: %w", err))
	}
	if err := validateMeters(payload.Usage); err != nil {
		return quotaUnavailable(snapshot, "incomplete usage data", fmt.Errorf("opencode: %w", err))
	}

	snapshot.Raw = &payload
	snapshot.Windows = windows(payload.Usage)
	if name, limited := limitedWindow(payload.Usage); limited {
		snapshot.Status = quota.StatusExhausted
		snapshot.Reason = name + ": rate-limited"
		return snapshot, nil
	}
	snapshot.Status = quota.StatusAvailable
	return snapshot, nil
}

// windows converts the usage meters into the three dashboard windows.
func windows(usage usageMeters) []quota.Window {
	return []quota.Window{
		meterWindow("rolling", usage.Rolling, fiveHourMinutes),
		meterWindow("weekly", usage.Weekly, weeklyMinutes),
		meterWindow("monthly", usage.Monthly, monthlyMinutes),
	}
}

func meterWindow(name string, meter usageMeter, windowMinutes int) quota.Window {
	window := quota.Window{Name: name, WindowMinutes: windowMinutes}
	if reset, err := time.Parse(time.RFC3339, meter.ResetsAt); err == nil {
		window.ResetAt = reset
	}
	if meter.Percent != nil {
		window.UsedPercent = clampPercent(*meter.Percent)
	}
	return window
}

// validateMeters requires the complete three-meter payload the endpoint
// documents, with a known status, a present percent, and a parseable reset
// on every meter. Anything less is a failed observation, never a fabricated
// 0%-used window: reporting it available would corrupt the dashboard and
// metrics with invented headroom.
func validateMeters(usage usageMeters) error {
	for _, meter := range []struct {
		name string
		m    usageMeter
	}{{"rolling", usage.Rolling}, {"weekly", usage.Weekly}, {"monthly", usage.Monthly}} {
		if meter.m.Status != "ok" && meter.m.Status != "rate-limited" {
			return fmt.Errorf("quota response %s meter has unknown status %q", meter.name, meter.m.Status)
		}
		if meter.m.Percent == nil {
			return fmt.Errorf("quota response missing %s percent", meter.name)
		}
		if meter.m.ResetsAt == "" {
			return fmt.Errorf("quota response missing %s meter", meter.name)
		}
		if _, err := time.Parse(time.RFC3339, meter.m.ResetsAt); err != nil {
			return fmt.Errorf("quota response %s meter has invalid resetsAt: %w", meter.name, err)
		}
	}
	return nil
}

// limitedWindow names the first meter the upstream refuses on, if any.
func limitedWindow(usage usageMeters) (string, bool) {
	for _, meter := range []struct {
		name string
		m    usageMeter
	}{{"rolling", usage.Rolling}, {"weekly", usage.Weekly}, {"monthly", usage.Monthly}} {
		if meter.m.Status == "rate-limited" {
			return meter.name, true
		}
	}
	return "", false
}

func clampPercent(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 100 {
		return 100
	}
	return value
}

// quotaUnavailable marks a snapshot display-only, never draining, and pairs it
// with the error the caller should log. Reason stays a fixed short string so
// no upstream body or credential can reach the dashboard.
func quotaUnavailable(snapshot quota.AccountSnapshot, reason string, err error) (quota.AccountSnapshot, error) {
	snapshot.Status = quota.StatusUnavailable
	snapshot.Reason = reason
	return snapshot, err
}
