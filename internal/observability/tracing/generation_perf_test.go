package tracing

import (
	"encoding/json"
	"strings"
	"testing"
)

// Byte-based extraction must keep the exact semantics of the previous
// copy-based scan: comments, done sentinels, whitespace payloads, missing
// content, and CRLF line endings.
func TestExtractSSEOutputEdgeCases(t *testing.T) {
	body := []byte(": keepalive\r\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\r\n\r\n" +
		"data:   \n\n" +
		"data: {\"choices\":[{\"delta\":{}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n" +
		"data: [DONE]\n\n")
	out := extractAssistantOutput(body, "text/event-stream")
	var msg assistantMessage
	if err := json.Unmarshal(out, &msg); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, out)
	}
	if msg.Content != "Hello" {
		t.Fatalf("content = %v, want Hello", msg.Content)
	}
	if got := extractAssistantOutput([]byte("data: {\"choices\":[{\"delta\":{}}]}\n\n"), "text/event-stream"); got != nil {
		t.Fatalf("no-content stream extracted %s, want nil", got)
	}
}

func BenchmarkExtractSSE(b *testing.B) {
	var sb strings.Builder
	for range 500 {
		sb.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"token iteration\"}}]}\n\n")
	}
	body := []byte(sb.String())
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if out := extractAssistantOutput(body, "text/event-stream"); out == nil {
			b.Fatal("expected output")
		}
	}
}
