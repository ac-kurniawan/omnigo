package api

import (
	"strings"
	"testing"
)

// The classifier's verdict must not change with the cheap prefilter: every
// payload that decodes to a reply must still classify, and every payload
// without one must still not.
func TestSSEContentEventClassificationUnchanged(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		{"text delta", `{"choices":[{"delta":{"content":"hi"}}]}`, true},
		{"tool call", `{"choices":[{"delta":{"tool_calls":[{"id":"1"}]}}]}`, true},
		{"role only", `{"choices":[{"delta":{"role":"assistant"}}]}`, false},
		{"reasoning only", `{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`, false},
		{"empty stop", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`, false},
		{"whitespace text", `{"choices":[{"delta":{"content":"  "}}]}`, false},
		{"escaped quote content", `{"choices":[{"delta":{"content":"say \"content\" loudly"}}]}`, true},
		{"content word in reasoning", `{"choices":[{"delta":{"reasoning_content":"the content field"}}]}`, false},
		// "text" is not a classified reply key (sseReplyPayload keys on
		// content/tool_calls); a parts frame without either is no reply.
		{"nested parts text only", `{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`, false},
		{"nested parts content", `{"candidates":[{"content":{"parts":[{"content":"hi"}]}}]}`, true},
		{"usage only", `{"choices":[],"usage":{"prompt_tokens":3}}`, false},
		{"escaped key", "{\"choices\":[{\"delta\":{\"con\\u0074ent\":\"hi\"}}]}", true},
		{"not json", `hello`, false},
		{"done", `[DONE]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sseContentEvent("", []byte(tc.data)); got != tc.want {
				t.Fatalf("sseContentEvent(%s) = %v, want %v", tc.data, got, tc.want)
			}
		})
	}
	if sseContentEvent("ping", []byte(`{"choices":[{"delta":{"content":"hi"}}]}`)) {
		t.Fatal("ping event with content classified as reply")
	}
}

func BenchmarkSSEContentEventReasoningOnly(b *testing.B) {
	payload := []byte(`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"working through the problem step by step"},"finish_reason":null}]}`)
	b.ReportAllocs()
	for b.Loop() {
		if sseContentEvent("", payload) {
			b.Fatal("reasoning-only frame classified as reply")
		}
	}
}

func BenchmarkSSEContentEventTextDelta(b *testing.B) {
	payload := []byte(`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hello world"},"finish_reason":null}]}`)
	b.ReportAllocs()
	for b.Loop() {
		if !sseContentEvent("", payload) {
			b.Fatal("text delta not classified as reply")
		}
	}
}

var perfSink bool

func BenchmarkBufferedWriterFeedUntilReply(b *testing.B) {
	// Preamble: many reasoning frames before the first text token — the
	// failover buffer classifies every one of them.
	var sb strings.Builder
	for range 200 {
		sb.WriteString(`data: {"choices":[{"delta":{"reasoning_content":"thinking"}}]}` + "\n\n")
	}
	sb.WriteString(`data: {"choices":[{"delta":{"content":"answer"}}]}` + "\n\n")
	body := []byte(sb.String())
	b.ReportAllocs()
	for b.Loop() {
		var s sseCommitState
		perfSink = s.feed(body)
	}
}
