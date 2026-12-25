package opencode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/provider"
	"github.com/ac-kurniawan/omnigo/internal/quota"
)

// usageBody mirrors a real GET /inference/go/v1/usage response: one meter per
// limit, percent already the used share of that window's own allowance.
const usageBody = `{"usage":{
  "rolling":{"status":"ok","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"},
  "weekly":{"status":"ok","percent":19,"resetsAt":"2026-11-16T00:00:00.000Z"},
  "monthly":{"status":"ok","percent":12,"resetsAt":"2026-12-01T00:00:00.000Z"}
}}`

func usageServer(t *testing.T, body string, allowStatus bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer oc_key_1" {
			t.Errorf("Authorization = %q, want Bearer oc_key_1", got)
		}
		if !allowStatus && r.URL.Path != "/inference/go/v1/usage" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
}

func fetchUsage(t *testing.T, srv *httptest.Server, baseURL string) quota.AccountSnapshot {
	t.Helper()
	if baseURL == "" {
		baseURL = srv.URL
	}
	p := New(provider.Config{Name: "oc", BaseURL: baseURL, Timeout: 5 * time.Second},
		&memoryCredStore{creds: provider.Credentials{APIKey: "oc_key_1"}}).(*Provider)
	snap, err := p.FetchQuota(context.Background(), provider.Credentials{APIKey: "oc_key_1"})
	if err != nil {
		t.Fatalf("FetchQuota: %v", err)
	}
	return snap
}

func windowByName(t *testing.T, snap quota.AccountSnapshot, name string) quota.Window {
	t.Helper()
	for _, w := range snap.Windows {
		if w.Name == name {
			return w
		}
	}
	t.Fatalf("missing %s window, got %+v", name, snap.Windows)
	return quota.Window{}
}

func TestFetchQuotaMeasuresEveryWindow(t *testing.T) {
	ts := usageServer(t, usageBody, false)
	defer ts.Close()
	// The test server URL carries no /inference/go infix; point the provider at
	// its own root so the derived path lands on the handler.
	snap := fetchUsage(t, ts, ts.URL+"/inference/go")
	if snap.Status != quota.StatusAvailable {
		t.Fatalf("Status = %q, want available", snap.Status)
	}
	if snap.Identity == "oc_key_1" {
		t.Error("Identity leaked the API key")
	}
	rolling := windowByName(t, snap, "rolling")
	if rolling.UsedPercent != 30 || rolling.WindowMinutes != 300 {
		t.Errorf("rolling = %+v, want 30%% used in a 300-minute window", rolling)
	}
	if want := time.Date(2026, 11, 21, 15, 0, 0, 0, time.UTC); !rolling.ResetAt.Equal(want) {
		t.Errorf("rolling ResetAt = %v, want %v", rolling.ResetAt, want)
	}
	weekly := windowByName(t, snap, "weekly")
	if weekly.UsedPercent != 19 || weekly.WindowMinutes != 10080 {
		t.Errorf("weekly = %+v, want 19%% used in a 10080-minute window", weekly)
	}
	monthly := windowByName(t, snap, "monthly")
	if monthly.UsedPercent != 12 || monthly.WindowMinutes != 43200 {
		t.Errorf("monthly = %+v, want 12%% used in a 43200-minute window", monthly)
	}
}

func TestFetchQuotaRateLimitedIsExhausted(t *testing.T) {
	body := `{"usage":{
	  "rolling":{"status":"rate-limited","percent":100,"resetsAt":"2026-11-21T15:00:00.000Z"},
	  "weekly":{"status":"ok","percent":19,"resetsAt":"2026-11-16T00:00:00.000Z"},
	  "monthly":{"status":"ok","percent":12,"resetsAt":"2026-12-01T00:00:00.000Z"}
	}}`
	ts := usageServer(t, body, false)
	defer ts.Close()
	snap := fetchUsage(t, ts, ts.URL+"/inference/go")
	if snap.Status != quota.StatusExhausted {
		t.Fatalf("Status = %q, want exhausted (rolling rate-limited)", snap.Status)
	}
	if snap.Reason != "rolling: rate-limited" {
		t.Errorf("Reason = %q, want %q", snap.Reason, "rolling: rate-limited")
	}
}

// A meter at 100% with status ok is a state upstream serves through in other
// providers; only rate-limited drains. Mirrors the Codex rule.
func TestFetchQuotaFullButOkIsAvailable(t *testing.T) {
	body := `{"usage":{
	  "rolling":{"status":"ok","percent":100,"resetsAt":"2026-11-21T15:00:00.000Z"},
	  "weekly":{"status":"ok","percent":19,"resetsAt":"2026-11-16T00:00:00.000Z"},
	  "monthly":{"status":"ok","percent":12,"resetsAt":"2026-12-01T00:00:00.000Z"}
	}}`
	ts := usageServer(t, body, false)
	defer ts.Close()
	snap := fetchUsage(t, ts, ts.URL+"/inference/go")
	if snap.Status != quota.StatusAvailable {
		t.Fatalf("Status = %q, want available", snap.Status)
	}
}

func TestUsageURLDerivation(t *testing.T) {
	tests := []struct {
		baseURL string
		want    string
	}{
		{"https://opencode.ai/inference/go", "https://opencode.ai/inference/go/v1/usage"},
		{"https://opencode.ai/inference/go/", "https://opencode.ai/inference/go/v1/usage"},
		{"https://opencode.ai/zen/go/v1", "https://opencode.ai/zen/go/v1/usage"},
		{"https://opencode.ai/zen/v1", "https://opencode.ai/zen/go/v1/usage"},
		{"https://example.com/inference/go", "https://example.com/inference/go/v1/usage"},
	}
	for _, tt := range tests {
		if got := usageURLFor(tt.baseURL); got != tt.want {
			t.Errorf("usageURLFor(%q) = %q, want %q", tt.baseURL, got, tt.want)
		}
	}
}

func TestFetchQuotaFailuresAreUnavailable(t *testing.T) {
	tests := []struct {
		name string
		body string
		code int
	}{
		{"upstream 403", "", http.StatusForbidden},
		{"garbage body", "not json", http.StatusOK},
		{"empty usage", `{"usage":{}}`, http.StatusOK},
		{"single meter", `{"usage":{"rolling":{"status":"ok","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"}}}`, http.StatusOK},
		{"bad resetsAt", `{"usage":{"rolling":{"status":"ok","percent":30,"resetsAt":"soon"},"weekly":{"status":"ok","percent":19,"resetsAt":"2026-11-16T00:00:00.000Z"},"monthly":{"status":"ok","percent":12,"resetsAt":"2026-12-01T00:00:00.000Z"}}}`, http.StatusOK},
		{"missing percent", `{"usage":{"rolling":{"status":"ok","resetsAt":"2026-11-21T15:00:00.000Z"},"weekly":{"status":"ok","percent":19,"resetsAt":"2026-11-16T00:00:00.000Z"},"monthly":{"status":"ok","percent":12,"resetsAt":"2026-12-01T00:00:00.000Z"}}}`, http.StatusOK},
		{"unknown status", `{"usage":{"rolling":{"status":"weird","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"},"weekly":{"status":"ok","percent":19,"resetsAt":"2026-11-16T00:00:00.000Z"},"monthly":{"status":"ok","percent":12,"resetsAt":"2026-12-01T00:00:00.000Z"}}}`, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.code)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer ts.Close()
			p := New(provider.Config{Name: "oc", BaseURL: ts.URL + "/inference/go", Timeout: 5 * time.Second},
				&memoryCredStore{creds: provider.Credentials{APIKey: "oc_key_1"}}).(*Provider)
			snap, err := p.FetchQuota(context.Background(), provider.Credentials{APIKey: "oc_key_1"})
			if err == nil {
				t.Fatal("FetchQuota error = nil, want failure")
			}
			if snap.Status != quota.StatusUnavailable {
				t.Fatalf("Status = %q, want unavailable (a failed read must never drain)", snap.Status)
			}
			if strings.Contains(snap.Identity, "oc_key_1") || strings.Contains(snap.Reason, "oc_key_1") || strings.Contains(err.Error(), "oc_key_1") {
				t.Errorf("credential leaked into Identity=%q Reason=%q err=%v", snap.Identity, snap.Reason, err)
			}
			if snap.Raw != nil {
				t.Errorf("Raw = %v, want nil on failure", snap.Raw)
			}
		})
	}
}

func TestFetchQuotaNoCredential(t *testing.T) {
	p := New(provider.Config{Name: "oc", Timeout: 5 * time.Second},
		&memoryCredStore{}).(*Provider)
	snap, err := p.FetchQuota(context.Background(), provider.Credentials{})
	if err == nil {
		t.Fatal("FetchQuota error = nil, want missing-credential failure")
	}
	if snap.Status != quota.StatusUnavailable {
		t.Fatalf("Status = %q, want unavailable", snap.Status)
	}
	if snap.Raw != nil {
		t.Errorf("Raw = %v, want nil on failure", snap.Raw)
	}
}
