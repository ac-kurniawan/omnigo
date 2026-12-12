package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/config"
	"github.com/ac-kurniawan/omnigo/internal/systemone"
)

// countingAsker stands in for the System One client: the decision cache must
// cut repeat calls for identical state+routes, never serve a stale verdict
// for different input, and never cache failures.
type countingAsker struct {
	calls   atomic.Int32
	choice  string
	noulMax string
	fail    error
}

func (c *countingAsker) ask(ctx context.Context, state string, questions []systemone.Question) (map[string]systemone.Answer, error) {
	c.calls.Add(1)
	if c.fail != nil {
		return nil, c.fail
	}
	out := map[string]systemone.Answer{}
	for _, q := range questions {
		if q.Type == systemone.TypeNoul {
			v := 0.1
			if q.ID == "route_"+c.noulMax {
				v = 0.9
			}
			out[q.ID] = systemone.Answer{Noul: v}
		} else {
			out[q.ID] = systemone.Answer{Choice: c.choice, Confidence: 0.9}
		}
	}
	return out, nil
}

func smartCacheRoutes() []config.SmartRoute {
	return []config.SmartRoute{
		{Name: "flash", Criteria: "Simple request.", Destination: "combo/flash"},
		{Name: "pro", Criteria: "Complex request.", Destination: "combo/pro"},
	}
}

func TestSmartDecisionCacheSkipsRepeatAsks(t *testing.T) {
	asker := &countingAsker{choice: "pro"}
	d := &systemOneDecider{mode: "choice", question: "which?", minConf: 0.5, ask: asker.ask}
	routes := smartCacheRoutes()

	for range 3 {
		v, err := d.Decide(context.Background(), "refactor auth", routes)
		if err != nil {
			t.Fatalf("Decide: %v", err)
		}
		if v.Route != "pro" {
			t.Fatalf("route = %q, want pro", v.Route)
		}
	}
	if got := asker.calls.Load(); got != 1 {
		t.Fatalf("upstream asks = %d, want 1 (cache)", got)
	}

	// Different state must not reuse the verdict.
	if _, err := d.Decide(context.Background(), "hello", routes); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if got := asker.calls.Load(); got != 2 {
		t.Fatalf("upstream asks after new state = %d, want 2", got)
	}

	// Changed criteria must not reuse the verdict either.
	changed := []config.SmartRoute{
		{Name: "flash", Criteria: "Simple request.", Destination: "combo/flash"},
		{Name: "pro", Criteria: "Anything at all.", Destination: "combo/pro"},
	}
	if _, err := d.Decide(context.Background(), "refactor auth", changed); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if got := asker.calls.Load(); got != 3 {
		t.Fatalf("upstream asks after criteria change = %d, want 3", got)
	}
}

func TestSmartDecisionCacheFanoutAndNoFailureCaching(t *testing.T) {
	asker := &countingAsker{noulMax: "flash"}
	d := &systemOneDecider{mode: config.DecisionModeFanout, question: "which?", minConf: 0.5, ask: asker.ask}
	for range 2 {
		v, err := d.Decide(context.Background(), "hi", smartCacheRoutes())
		if err != nil {
			t.Fatalf("Decide: %v", err)
		}
		if v.Route != "flash" {
			t.Fatalf("route = %q, want flash", v.Route)
		}
	}
	if got := asker.calls.Load(); got != 1 {
		t.Fatalf("fanout asks = %d, want 1 (cache)", got)
	}

	// Failures are never cached: a recovered upstream must be retried.
	asker.fail = errors.New("upstream down")
	d2 := &systemOneDecider{mode: "choice", question: "which?", minConf: 0.5, ask: asker.ask}
	before := asker.calls.Load()
	for range 2 {
		if _, err := d2.Decide(context.Background(), "hi", smartCacheRoutes()); err == nil {
			t.Fatal("expected error")
		}
	}
	if got := asker.calls.Load(); got != before+2 {
		t.Fatalf("failed asks = %d, want %d (no caching)", got, before+2)
	}
}

// An expired entry must re-ask; a verdict below the confidence floor errors
// out of Decide and must never be cached.
func TestSmartDecisionCacheTTLAndLowConfidence(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	asker := &countingAsker{choice: "pro"}
	d := &systemOneDecider{mode: "choice", question: "which?", minConf: 0.5, ask: asker.ask,
		now: func() time.Time { return now }}
	routes := smartCacheRoutes()
	for range 2 {
		if _, err := d.Decide(context.Background(), "refactor auth", routes); err != nil {
			t.Fatal(err)
		}
	}
	if got := asker.calls.Load(); got != 1 {
		t.Fatalf("asks before expiry = %d, want 1", got)
	}
	now = now.Add(smartDecisionCacheTTL + time.Second)
	if _, err := d.Decide(context.Background(), "refactor auth", routes); err != nil {
		t.Fatal(err)
	}
	if got := asker.calls.Load(); got != 2 {
		t.Fatalf("asks after expiry = %d, want 2", got)
	}

	low := &countingAsker{choice: "pro"}
	d2 := &systemOneDecider{mode: "choice", question: "which?", minConf: 0.99, ask: low.ask}
	for range 2 {
		if _, err := d2.Decide(context.Background(), "refactor auth", routes); err == nil {
			t.Fatal("expected low-confidence error")
		}
	}
	if got := low.calls.Load(); got != 2 {
		t.Fatalf("low-confidence asks = %d, want 2 (never cached)", got)
	}
}
