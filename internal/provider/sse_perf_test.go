package provider

import (
	"context"
	"strings"
	"testing"
)

// A single line larger than the pooled 64KiB starter buffer must still be
// delivered intact (the scanner grows up to MaxSSELine).
func TestReadSSELongLineBeyondStarterBuffer(t *testing.T) {
	long := strings.Repeat("x", 200*1024)
	feed := "data: " + long + "\n\n"
	got, err := drainSSE(t, feed)
	if err != nil {
		t.Fatalf("ReadSSE: %v", err)
	}
	if len(got) != 1 || got[0].data != long {
		t.Fatalf("events = %d, first len = %d, want 1/%d", len(got), len(firstData(got)), len(long))
	}
}

func firstData(events []sseEvent) string {
	if len(events) == 0 {
		return ""
	}
	return events[0].data
}

func BenchmarkReadSSE(b *testing.B) {
	var sb strings.Builder
	for range 500 {
		sb.WriteString("event: response.output_text.delta\n")
		sb.WriteString(`data: {"type":"response.output_text.delta","delta":"token iteration"}` + "\n\n")
	}
	feed := sb.String()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		n := 0
		err := ReadSSE(context.Background(), strings.NewReader(feed), "bench", func(string, []byte) error {
			n++
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
		if n != 500 {
			b.Fatalf("events = %d, want 500", n)
		}
	}
}
