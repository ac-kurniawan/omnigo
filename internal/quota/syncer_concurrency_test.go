package quota

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// PollOnce must fetch targets concurrently (bounded): many slow upstreams
// must not serialize one quota cycle. Every target is still fetched exactly
// once and cancellation still stops launches.
func TestSyncerPollOnceFetchesConcurrently(t *testing.T) {
	const n = 12
	targets := make([]Target, n)
	for i := range targets {
		targets[i] = Target{Provider: "p", Identity: fmt.Sprintf("id-%d", i), Account: fmt.Sprintf("id-%d", i)}
	}
	var inFlight, maxInFlight, calls atomic.Int32
	release := make(chan struct{})
	fetch := func(ctx context.Context, provider, identity string) (AccountSnapshot, error) {
		cur := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if cur <= m || maxInFlight.CompareAndSwap(m, cur) {
				break
			}
		}
		calls.Add(1)
		<-release
		inFlight.Add(-1)
		return AccountSnapshot{Provider: provider, Identity: identity, Status: StatusAvailable, ObservedAt: time.Now()}, nil
	}
	s := NewSyncer(Options{
		Cache:   NewCache(),
		Targets: fixedTargets(targets...),
		Fetch:   fetch,
	})
	done := make(chan struct{})
	go func() {
		s.PollOnce(context.Background())
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && maxInFlight.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PollOnce did not finish")
	}
	if got := maxInFlight.Load(); got < 2 || got > pollWorkers {
		t.Fatalf("max concurrent fetches = %d, want 2..%d (bounded workers)", got, pollWorkers)
	}
	if got := calls.Load(); got != n {
		t.Fatalf("fetch calls = %d, want %d", got, n)
	}
	for _, target := range targets {
		if _, ok := s.Cache().Get(target.Provider, target.Identity); !ok {
			t.Fatalf("snapshot for %s/%s missing after poll", target.Provider, target.Identity)
		}
	}
}
