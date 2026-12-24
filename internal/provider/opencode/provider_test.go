package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/auth"
	"github.com/ac-kurniawan/omnigo/internal/provider"
	"github.com/ac-kurniawan/omnigo/internal/vault"
)

type memoryCredStore struct {
	creds provider.Credentials
}

func (s *memoryCredStore) Get() provider.Credentials { return s.creds }
func (s *memoryCredStore) Put(c provider.Credentials) error {
	s.creds = c
	return nil
}

func TestRegistration(t *testing.T) {
	factory, ok := provider.Get("opencode")
	if !ok {
		t.Fatal("expected opencode to be registered in provider registry")
	}
	p := factory(provider.Config{Name: "opencode-test"}, &memoryCredStore{})
	if p == nil {
		t.Fatal("expected non-nil provider from factory")
	}
	if p.Name() != "opencode-test" {
		t.Fatalf("expected name opencode-test, got %s", p.Name())
	}
}

func TestDefaultAndCustomBaseURL(t *testing.T) {
	store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123"}}
	pDef := New(provider.Config{Name: "opencode"}, store).(*Provider)
	if pDef.baseURL != "https://opencode.ai/zen/go/v1" {
		t.Fatalf("expected default baseURL https://opencode.ai/zen/go/v1, got %s", pDef.baseURL)
	}

	pCustom := New(provider.Config{Name: "opencode", BaseURL: "https://opencode.ai/inference/go/"}, store).(*Provider)
	if pCustom.baseURL != "https://opencode.ai/inference/go" {
		t.Fatalf("expected trimmed baseURL https://opencode.ai/inference/go, got %s", pCustom.baseURL)
	}
}

func TestClassifyModel(t *testing.T) {
	tests := []struct {
		model    string
		expected protocol
	}{
		{"claude-haiku-5-5", protocolMessages},
		{"claude-3-5-sonnet", protocolMessages},
		{"gpt-5.6-luna", protocolResponses},
		{"gpt-6-luna", protocolResponses},
		{"grok-3", protocolResponses},
		{"muse-spark-v1", protocolResponses},
		{"deepseek-v4.1-flash", protocolChat},
		{"glm-5", protocolChat},
		{"kimi-k2", protocolChat},
		{"minimax-text-01", protocolChat},
		{"qwen-2.5-72b", protocolMessages},
		{"unknown-model", protocolChat},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			got := classifyModel(tt.model)
			if got != tt.expected {
				t.Fatalf("model %s: expected %v, got %v", tt.model, tt.expected, got)
			}
		})
	}
}

func TestStableSessionID(t *testing.T) {
	// Test with explicit session_id
	reqWithSession := provider.ChatRequest{
		Raw: []byte(`{"session_id":"my-session-123"}`),
	}
	id1 := stableSessionID(context.Background(), reqWithSession)
	if !strings.HasPrefix(id1, "ses_") || len(id1) != 36 {
		t.Fatalf("expected ses_<32hex>, got %s", id1)
	}

	// Test with caller context
	caller := &auth.Caller{}
	caller.Set(vault.ClientKey{ID: "user-456"})
	ctx := auth.WithCaller(context.Background(), caller)
	id2 := stableSessionID(ctx, provider.ChatRequest{})
	if !strings.HasPrefix(id2, "ses_") {
		t.Fatalf("expected ses_ prefix, got %s", id2)
	}

	// Test with raw key
	reqWithKey := provider.ChatRequest{
		Raw: []byte(`{"prompt_cache_key":"pc_789"}`),
	}
	id3 := stableSessionID(context.Background(), reqWithKey)
	if id3 == id2 {
		t.Fatalf("stable session id should be deterministic")
	}
}

func TestChatCompletionsDispatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "wrong path", 404)
			return
		}
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "missing auth", 401)
			return
		}
		if r.Header.Get("User-Agent") != customUserAgent {
			http.Error(w, "missing UA", 400)
			return
		}
		if r.Header.Get(sessionHeader) == "" {
			http.Error(w, "missing session header", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"cmpl-123","object":"chat.completion","choices":[{"delta":{"content":"hi"}}]}`))
	}))
	defer server.Close()

	store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123"}}
	p := New(provider.Config{Name: "opencode", BaseURL: server.URL}, store).(*Provider)

	req := provider.ChatRequest{
		Model:    "deepseek-v4.1-flash",
		Stream:   false,
		Messages: []provider.Message{{Role: "user", Content: "hi"}},
	}
	rec := httptest.NewRecorder()
	if err := p.ChatCompletion(context.Background(), req, rec); err != nil {
		t.Fatal(err)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("expected non-empty response body")
	}
}

func TestMessagesDispatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/messages" {
			http.Error(w, "wrong path", 404)
			return
		}
		if r.Header.Get("x-api-key") == "" {
			http.Error(w, "missing x-api-key", 401)
			return
		}
		if r.Header.Get("anthropic-version") != anthropicVersion {
			http.Error(w, "missing anthropic-version", 400)
			return
		}
		if r.Header.Get(sessionHeader) == "" {
			http.Error(w, "missing session header", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"msg_123","content":[{"type":"text","text":"hi"}]}`))
	}))
	defer server.Close()

	store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123"}}
	p := New(provider.Config{Name: "opencode", BaseURL: server.URL}, store).(*Provider)

	req := provider.ChatRequest{
		Model:    "claude-haiku-5-5",
		Stream:   false,
		Messages: []provider.Message{{Role: "user", Content: "hi"}},
	}
	rec := httptest.NewRecorder()
	if err := p.ChatCompletion(context.Background(), req, rec); err != nil {
		t.Fatal(err)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("expected non-empty response body")
	}
}

func TestResponsesDispatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.Error(w, "wrong path", 404)
			return
		}
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "missing auth", 401)
			return
		}
		if r.Header.Get(sessionHeader) == "" {
			http.Error(w, "missing session header", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"type\":\"response.created\"}\n\n"))
		w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"))
		w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123"}}
	p := New(provider.Config{Name: "opencode", BaseURL: server.URL}, store).(*Provider)

	req := provider.ChatRequest{
		Model:    "gpt-5.6-luna",
		Stream:   true,
		Messages: []provider.Message{{Role: "user", Content: "hi"}},
	}
	rec := httptest.NewRecorder()
	if err := p.ChatCompletion(context.Background(), req, rec); err != nil {
		t.Fatal(err)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("expected non-empty response body")
	}
}

// captureUpstreamBody runs one ChatCompletion against a fake upstream and
// returns the JSON body the provider sent.
func captureUpstreamBody(t *testing.T, req provider.ChatRequest, handler http.HandlerFunc) []byte {
	t.Helper()
	var captured []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := new(strings.Builder)
		if _, err := io.Copy(body, r.Body); err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		captured = []byte(body.String())
		handler(w, r)
	}))
	defer server.Close()

	store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123"}}
	p := New(provider.Config{Name: "opencode", BaseURL: server.URL}, store).(*Provider)
	if err := p.ChatCompletion(context.Background(), req, httptest.NewRecorder()); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if captured == nil {
		t.Fatal("upstream never received a request")
	}
	return captured
}

// effortRequest is the request shape every effort test starts from: a streamed
// turn for model, asking for level.
func effortRequest(model, level string) provider.ChatRequest {
	return provider.ChatRequest{
		Model:    model,
		Stream:   true,
		Effort:   level,
		Messages: []provider.Message{{Role: "user", Content: "hi"}},
	}
}

// The chat protocol carries the level in reasoning_effort, next to the bare
// model id, even when the id itself names no reasoning family.
func TestChatCompletionsCarriesTargetEffort(t *testing.T) {
	captured := captureUpstreamBody(t, effortRequest("deepseek-v4.1-flash", "high"), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: [DONE]\n\n"))
	})
	var body map[string]any
	_ = json.Unmarshal(captured, &body)
	if got := body["reasoning_effort"]; got != "high" {
		t.Errorf("reasoning_effort = %v, want high (%s)", got, captured)
	}
	if got := body["model"]; got != "deepseek-v4.1-flash" {
		t.Errorf("model = %v, want the bare base id (%s)", got, captured)
	}
}

// Without a target effort the chat body is forwarded unchanged: no injected
// key, and the client's numbers keep their exact spelling.
func TestChatCompletionsWithoutEffortLeavesBodyAlone(t *testing.T) {
	raw := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"seed":9007199254740993}`)
	req := provider.ChatRequest{Model: "deepseek-v4.1-flash", Stream: true, Raw: raw, Parsed: provider.ParseBody(raw)}
	captured := captureUpstreamBody(t, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: [DONE]\n\n"))
	})
	if strings.Contains(string(captured), "reasoning_effort") {
		t.Errorf("effort key injected without a target effort: %s", captured)
	}
	if !strings.Contains(string(captured), "9007199254740993") {
		t.Errorf("body was rewritten and lost the exact integer: %s", captured)
	}
}

// The effort rewrite must not corrupt numbers: a float64 round trip turns this
// seed into 9007199254740992.
func TestChatCompletionsEffortKeepsIntegerFidelity(t *testing.T) {
	raw := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"seed":9007199254740993}`)
	req := provider.ChatRequest{Model: "deepseek-v4.1-flash", Stream: true, Effort: "high", Raw: raw, Parsed: provider.ParseBody(raw)}
	captured := captureUpstreamBody(t, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: [DONE]\n\n"))
	})
	if !strings.Contains(string(captured), `"reasoning_effort":"high"`) {
		t.Errorf("effort missing from the rewritten body: %s", captured)
	}
	if !strings.Contains(string(captured), "9007199254740993") {
		t.Errorf("rewrite lost the exact integer: %s", captured)
	}
}

// A client-sent reasoning object keeps its other fields; the target only sets
// effort.
func TestResponsesEffortMergesIntoExistingReasoning(t *testing.T) {
	raw := []byte(`{"model":"gpt-5.6-luna","messages":[{"role":"user","content":"hi"}],"reasoning":{"summary":"auto"}}`)
	req := provider.ChatRequest{Model: "gpt-5.6-luna", Stream: true, Effort: "high", Raw: raw, Parsed: provider.ParseBody(raw)}
	captured := captureUpstreamBody(t, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
	})
	var body map[string]any
	_ = json.Unmarshal(captured, &body)
	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning == nil || reasoning["effort"] != "high" {
		t.Errorf("reasoning.effort = %v, want high (%s)", reasoning, captured)
	}
	if reasoning["summary"] != "auto" {
		t.Errorf("client reasoning.summary was dropped: %s", captured)
	}
}

// The responses protocol nests the level under reasoning.effort, merging into
// the reasoning object a client may already have sent.
func TestResponsesCarriesTargetEffort(t *testing.T) {
	captured := captureUpstreamBody(t, effortRequest("gpt-5.6-luna", "high"), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
	})
	var body map[string]any
	_ = json.Unmarshal(captured, &body)
	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning == nil || reasoning["effort"] != "high" {
		t.Errorf("reasoning.effort = %v, want high (%s)", reasoning, captured)
	}
}

// The Anthropic messages protocol carries the level in output_config.effort,
// the field zen's Anthropic adapter reads.
func TestMessagesCarriesTargetEffort(t *testing.T) {
	captured := captureUpstreamBody(t, effortRequest("claude-haiku-5-5", "high"), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	})
	var body map[string]any
	_ = json.Unmarshal(captured, &body)
	config, _ := body["output_config"].(map[string]any)
	if config == nil || config["effort"] != "high" {
		t.Errorf("output_config.effort = %v, want high (%s)", config, captured)
	}
}

// Without a target effort the messages body carries no output_config, so a
// plain request keeps the upstream's own default reasoning.
func TestMessagesWithoutEffortOmitsOutputConfig(t *testing.T) {
	captured := captureUpstreamBody(t, effortRequest("claude-haiku-5-5", ""), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	})
	if strings.Contains(string(captured), "output_config") {
		t.Errorf("output_config injected without a target effort: %s", captured)
	}
}

func TestModelsEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.Error(w, "wrong path", 404)
			return
		}
		if r.Header.Get("User-Agent") != customUserAgent {
			http.Error(w, "wrong user-agent", 400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer oc_sk_123" {
			http.Error(w, "unauthorized", 401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"data": [
				{
					"id": "deepseek-v4.1-flash",
					"name": "DeepSeek V4.1 Flash",
					"capabilities": {
						"reasoning": {
							"effort": {
								"efforts": ["low", "medium", "high"],
								"default": "medium"
							}
						}
					}
				},
				{
					"id": "glm-5"
				}
			]
		}`))
	}))
	defer server.Close()

	store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123"}}
	p := New(provider.Config{Name: "opencode", BaseURL: server.URL}, store).(*Provider)

	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(models))
	}
	if models[0].ID != "deepseek-v4.1-flash" || models[0].Name != "DeepSeek V4.1 Flash" {
		t.Fatalf("unexpected model[0]: %+v", models[0])
	}
	if models[0].Capabilities == nil || !models[0].Capabilities.Reasoning {
		t.Fatalf("expected reasoning capabilities on model 0, got %+v", models[0].Capabilities)
	}
	if len(models[0].Capabilities.ReasoningEfforts) != 3 || models[0].Capabilities.DefaultEffort != "medium" {
		t.Fatalf("unexpected efforts: %+v", models[0].Capabilities)
	}
	if models[1].ID != "glm-5" || models[1].Name != "glm-5" || models[1].Capabilities != nil {
		t.Fatalf("unexpected model[1]: %+v", models[1])
	}
}

func TestTestEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[]}`))
			return
		}
		http.Error(w, "unexpected", 404)
	}))
	defer server.Close()

	store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123"}}
	p := New(provider.Config{Name: "opencode", BaseURL: server.URL}, store).(*Provider)

	res := p.Test(context.Background())
	if !res.OK {
		t.Fatalf("expected Test OK, got %v", res)
	}

	// Test failure case
	serverFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}))
	defer serverFail.Close()

	pFail := New(provider.Config{Name: "opencode", BaseURL: serverFail.URL}, store).(*Provider)
	resFail := pFail.Test(context.Background())
	if resFail.OK || resFail.Error == "" {
		t.Fatalf("expected Test failure, got %+v", resFail)
	}
}

func TestUsageReportingAndErrorSanitization(t *testing.T) {
	t.Run("ChatCompletions Usage", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"cmpl-1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":20}}`))
		}))
		defer server.Close()

		store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123", AccountID: "acc-1"}}
		p := New(provider.Config{Name: "opencode", BaseURL: server.URL}, store).(*Provider)

		var captured provider.TokenUsage
		ctx := provider.WithUsageSink(context.Background(), func(u provider.TokenUsage) {
			captured = u
		})

		rec := httptest.NewRecorder()
		err := p.ChatCompletion(ctx, provider.ChatRequest{Model: "deepseek-v4.1-flash"}, rec)
		if err != nil {
			t.Fatal(err)
		}
		if !captured.Present || captured.InputTokens != 10 || captured.OutputTokens != 20 {
			t.Fatalf("unexpected captured usage: %+v", captured)
		}
		if captured.Account != "acc-1" {
			t.Fatalf("expected account acc-1, got %q", captured.Account)
		}
	})

	t.Run("Error Sanitization", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "sensitive internal leak with secret oc_sk_secret_token", http.StatusBadRequest)
		}))
		defer server.Close()

		store := &memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk_123"}}
		p := New(provider.Config{Name: "opencode", BaseURL: server.URL}, store).(*Provider)

		rec := httptest.NewRecorder()
		err := p.ChatCompletion(context.Background(), provider.ChatRequest{Model: "deepseek-v4.1-flash"}, rec)
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "oc_sk_secret_token") {
			t.Fatalf("error contains raw upstream secret: %v", err)
		}
		if !strings.Contains(err.Error(), "opencode: upstream status 400") {
			t.Fatalf("expected sanitized status error, got: %v", err)
		}
	})
}

// Silence past the provider idle window, once bytes flow, must surface as
// ErrUpstreamStall well before the caller's own deadline, for every opencode
// protocol. (Silence before the first byte is prefill, bounded by the total
// stream budget instead — see TestResponsesTrickleEndsAtTotalBudget.)
func TestStalledUpstreamEndsEachProtocol(t *testing.T) {
	// glm-5 classifies to the chat-completions passthrough, gpt-5 to the
	// responses translator, claude-* to messages: one subtest per protocol.
	for _, tc := range []struct{ name, model, frame string }{
		{"chat", "glm-5", `data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\n"},
		{"responses", "gpt-5", `data: {"type":"response.created","response":{"status":"in_progress"}}` + "\n\n"},
		{"messages", "claude-haiku-5-5", "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"x\",\"usage\":{\"input_tokens\":5}}}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := make(chan struct{})
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				// One valid frame arms the idle bound; the silence after it
				// is the stall under test.
				_, _ = w.Write([]byte(tc.frame))
				w.(http.Flusher).Flush()
				close(headers)
				<-release
			}))
			defer upstream.Close()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()

			p := New(provider.Config{Name: "oc", BaseURL: upstream.URL, Timeout: 50 * time.Millisecond, StreamTimeout: time.Minute},
				&memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk"}})

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			start := time.Now()
			err := p.ChatCompletion(ctx, provider.ChatRequest{
				Model: tc.model, Stream: true,
				Messages: []provider.Message{{Role: "user", Content: "hi"}},
			}, httptest.NewRecorder())
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("stalled upstream reported success")
			}
			if !errors.Is(err, provider.ErrUpstreamStall) {
				t.Fatalf("err = %v, want ErrUpstreamStall", err)
			}
			if elapsed >= 3*time.Second {
				t.Fatalf("returned at the caller deadline (%s), not the idle window", elapsed)
			}
			select {
			case <-headers:
			case <-time.After(time.Second):
				t.Fatal("upstream never received the request")
			}
		})
	}
}

// A trickling Responses stream (bytes keep arriving, completion never does)
// must end at the total stream budget, not run until the caller gives up.
func TestResponsesTrickleEndsAtTotalBudget(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		frame := []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n")
		for {
			select {
			case <-r.Context().Done():
				return
			case <-release:
				return
			default:
			}
			if _, err := w.Write(frame); err != nil {
				return
			}
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-release:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}))
	defer upstream.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	p := New(provider.Config{Name: "oc", BaseURL: upstream.URL, Timeout: 5 * time.Second, StreamTimeout: 80 * time.Millisecond},
		&memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk"}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := p.ChatCompletion(ctx, provider.ChatRequest{
		Model: "gpt-5-codex", Stream: true,
		Messages: []provider.Message{{Role: "user", Content: "hi"}},
	}, httptest.NewRecorder())
	elapsed := time.Since(start)
	if !errors.Is(err, provider.ErrUpstreamStall) {
		t.Fatalf("err = %v, want ErrUpstreamStall at the total budget", err)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("trickle ran %s, want the 80ms budget to end it", elapsed)
	}
}

// A buffered (non-streaming) Responses request runs upstream streaming but
// must still end at the bounded client's total timeout while frames trickle.
func TestResponsesBufferedRequestEndsAtClientTimeout(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		frame := []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n")
		for {
			select {
			case <-r.Context().Done():
				return
			case <-release:
				return
			default:
			}
			if _, err := w.Write(frame); err != nil {
				return
			}
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-release:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}))
	defer upstream.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	p := New(provider.Config{Name: "oc", BaseURL: upstream.URL, Timeout: 60 * time.Millisecond, StreamTimeout: time.Minute},
		&memoryCredStore{creds: provider.Credentials{APIKey: "oc_sk"}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := p.ChatCompletion(ctx, provider.ChatRequest{
		Model: "gpt-5-codex", Stream: false,
		Messages: []provider.Message{{Role: "user", Content: "hi"}},
	}, httptest.NewRecorder())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("buffered trickle reported success")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("buffered request ran %s, want the 60ms client timeout to end it", elapsed)
	}
}
