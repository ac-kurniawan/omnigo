package combo

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTrackerInMemory(t *testing.T) {
	tr := NewTracker("")
	target := Target{Provider: "openai", Model: "gpt-4o"}

	if tr.IsDrained(target) {
		t.Fatal("target should not be drained initially")
	}

	tr.MarkDrained(target, 50*time.Millisecond, "rate limit exceeded (429)")

	if !tr.IsDrained(target) {
		t.Fatal("target should be drained after MarkDrained")
	}

	if got := tr.DrainReason(target); got != "rate limit exceeded (429)" {
		t.Fatalf("DrainReason = %q, want 'rate limit exceeded (429)'", got)
	}

	remaining := tr.DrainRemaining(target)
	if remaining <= 0 || remaining > 50*time.Millisecond {
		t.Fatalf("unexpected drain remaining: %v", remaining)
	}

	time.Sleep(60 * time.Millisecond)

	if tr.IsDrained(target) {
		t.Fatal("target should have expired drain")
	}
	if got := tr.DrainReason(target); got != "" {
		t.Fatalf("expected empty reason after expiration, got %q", got)
	}
}

func TestTrackerClear(t *testing.T) {
	tr := NewTracker("")
	target := Target{Provider: "openai", Model: "gpt-4o"}

	tr.MarkDrained(target, time.Minute, "upstream 503")
	if !tr.IsDrained(target) {
		t.Fatal("expected drained")
	}

	tr.Clear(target)
	if tr.IsDrained(target) {
		t.Fatal("expected target to be cleared")
	}
	if got := tr.DrainReason(target); got != "" {
		t.Fatalf("expected empty reason after clear, got %q", got)
	}
}

func TestTrackerClearAllAndCount(t *testing.T) {
	tr := NewTracker("")
	t1 := Target{Provider: "openai", Model: "gpt-4o"}
	t2 := Target{Provider: "agy", Model: "gemini-2.5"}

	if tr.DrainedCount() != 0 {
		t.Fatalf("expected 0 drained, got %d", tr.DrainedCount())
	}

	tr.MarkDrained(t1, time.Minute, "rate limit")
	tr.MarkDrained(t2, time.Minute, "500 error")

	if tr.DrainedCount() != 2 {
		t.Fatalf("expected 2 drained, got %d", tr.DrainedCount())
	}

	tr.ClearAll()

	if tr.DrainedCount() != 0 {
		t.Fatalf("expected 0 drained after ClearAll, got %d", tr.DrainedCount())
	}
	if tr.IsDrained(t1) || tr.IsDrained(t2) {
		t.Fatal("expected all targets to be cleared")
	}
}

func TestTrackerPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "drains.json")

	tr1 := NewTracker(path)
	t1 := Target{Provider: "p1", Model: "m1"}
	t2 := Target{Provider: "p2", Model: "m2"}

	tr1.MarkDrained(t1, 10*time.Second, "quota exceeded")
	tr1.MarkDrained(t2, 20*time.Second, "timeout after 30s")
	if err := tr1.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Verify file was written
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("expected drains.json to exist: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("drains.json permissions = %o, want 600", got)
	}

	// Create new tracker pointing to same file
	tr2 := NewTracker(path)
	if !tr2.IsDrained(t1) {
		t.Fatalf("expected t1 to be drained after reload")
	}
	if tr2.DrainReason(t1) != "quota exceeded" {
		t.Fatalf("reason for t1 = %q, want 'quota exceeded'", tr2.DrainReason(t1))
	}
	if !tr2.IsDrained(t2) {
		t.Fatalf("expected t2 to be drained after reload")
	}
	if tr2.DrainReason(t2) != "timeout after 30s" {
		t.Fatalf("reason for t2 = %q, want 'timeout after 30s'", tr2.DrainReason(t2))
	}

	// Clearing in tr2 removes it and updates file
	tr2.Clear(t1)
	if err := tr2.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	tr3 := NewTracker(path)
	if tr3.IsDrained(t1) {
		t.Fatalf("expected t1 to remain cleared after reload")
	}
	if !tr3.IsDrained(t2) {
		t.Fatalf("expected t2 to remain drained in tr3")
	}
}

func TestTrackerMarkDrainedPersistsAsynchronously(t *testing.T) {
	tr := NewTracker(filepath.Join(t.TempDir(), "drains.json"))
	started := make(chan struct{})
	release := make(chan struct{})
	tr.writeFile = func(string, []byte, os.FileMode) error {
		close(started)
		<-release
		return nil
	}
	tr.MarkDrained(Target{Provider: "p", Model: "m"}, time.Minute, "test")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("background persistence did not start")
	}
	close(release)
}

func TestTrackerLogsDrainAndClear(t *testing.T) {
	var buf bytes.Buffer
	origWriter := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origWriter)

	tr := NewTracker("")
	t1 := Target{Provider: "openai", Model: "gpt-4o"}

	tr.MarkDrained(t1, 30*time.Second, "status 429: rate limited")
	if !strings.Contains(buf.String(), "[drained] openai/gpt-4o for 30s (reason: status 429: rate limited)") {
		t.Fatalf("log missing drain entry, got: %s", buf.String())
	}

	buf.Reset()
	tr.Clear(t1)
	if !strings.Contains(buf.String(), "[drained-cleared] openai/gpt-4o") {
		t.Fatalf("log missing clear entry, got: %s", buf.String())
	}
}

// Drain state keys on the display id (base plus effort), so a stored drain file
// written for the old suffixed encoding still matches, and two efforts of one
// model stay independent.
func TestTrackerKeysEffortTargetsByDisplayID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drains.json")
	tr := NewTracker(path)
	high := Target{Provider: "oai", Model: "o3-mini", Effort: "high"}
	tr.MarkDrained(high, time.Minute, "429")
	if err := tr.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read drains: %v", err)
	}
	if !strings.Contains(string(raw), `"oai/o3-mini-high"`) {
		t.Fatalf("drain key = %s, want oai/o3-mini-high (the pre-effort-field key)", raw)
	}
	if !tr.IsDrained(high) {
		t.Fatal("high effort target not drained")
	}
	if tr.IsDrained(Target{Provider: "oai", Model: "o3-mini", Effort: "low"}) {
		t.Fatal("low effort target inherited the high effort drain")
	}
	if tr.IsDrained(Target{Provider: "oai", Model: "o3-mini"}) {
		t.Fatal("default-effort target inherited the high effort drain")
	}
}

func TestTrackerFlushReturnsPersistError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drains.json")
	tr := NewTracker(path)
	tr.writeFile = func(string, []byte, os.FileMode) error {
		return errors.New("disk full")
	}
	tr.MarkDrained(Target{Provider: "p", Model: "m"}, time.Minute, "test")
	if err := tr.Flush(); err == nil {
		t.Fatal("Flush should report the persist failure")
	}
	// A later successful persist clears the error.
	tr.writeFile = func(string, []byte, os.FileMode) error { return nil }
	if err := tr.Flush(); err != nil {
		t.Fatalf("Flush after recovery: %v", err)
	}
}
