package cache

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Stored values are immutable: Set snapshots the caller's slice, and Get
// hands the same bytes to every reader. Mutating the caller's original
// after Set must not change what Get returns.
func TestLRUCacheValueIsolation(t *testing.T) {
	c := NewLRUCache(4)
	ctx := context.Background()
	orig := []byte("hello")
	if err := c.Set(ctx, "k", orig, time.Minute); err != nil {
		t.Fatal(err)
	}
	orig[0] = 'X'
	got, err := c.Get(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("stored value = %q, want hello (Set must copy in)", got)
	}
	again, err := c.Get(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if &got[0] != &again[0] {
		t.Fatal("Get copied the value; cached bytes must be returned as-is")
	}
}

func BenchmarkLRUCacheGetHit(b *testing.B) {
	c := NewLRUCache(1000)
	ctx := context.Background()
	payload := make([]byte, 4096)
	for i := range 1000 {
		_ = c.Set(ctx, fmt.Sprintf("k%d", i), payload, time.Minute)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := c.Get(ctx, "k999"); err != nil {
			b.Fatal(err)
		}
	}
}
