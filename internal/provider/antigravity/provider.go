package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/effort"
	"github.com/ac-kurniawan/omnigo/internal/provider"
)

type Provider struct {
	name          string
	baseURL       string
	store         provider.CredStore
	client        *http.Client
	stream        *http.Client
	idle          time.Duration
	streamTimeout time.Duration
	pool          provider.AccountPool
	tokens        *sync.Map
}

// maxSSELine is the longest Gemini SSE line the scanner will accept. Thinking
// frames arrive as one line, and a long thought runs past a megabyte; the
// scanner's default cap then ends the stream with "token too long" wherever
// the thought happened to be. 50 MiB matches the bound CLIProxyAPI gives the
// same upstream.
const maxSSELine = 50 * 1024 * 1024

var sseBufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64*1024)
		return &b
	},
}

func New(cfg provider.Config, store provider.CredStore) provider.Provider {
	resolved := BaseURL()
	if base := strings.TrimRight(cfg.BaseURL, "/"); base != "" {
		resolved = normalizeBaseURL(base)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	client := &http.Client{Timeout: timeout, Transport: cfg.Transport}
	tokens := cfg.TokenManagers
	if tokens == nil {
		tokens = &sync.Map{}
	}
	return &Provider{
		name:          cfg.Name,
		baseURL:       resolved,
		store:         store,
		client:        client,
		stream:        provider.StreamClient(client),
		idle:          timeout,
		streamTimeout: cfg.StreamTimeout,
		tokens:        tokens,
	}
}

// normalizeBaseURL redirects the legacy cloudcode-pa host to the daily host
// the official Antigravity CLI uses. Existing user configs seeded with the
// legacy host otherwise keep hitting the endpoint that 429s consumer accounts.
func normalizeBaseURL(base string) string {
	const legacy = "https://cloudcode-pa.googleapis.com"
	if strings.TrimRight(base, "/") == legacy {
		return defaultBaseURL
	}
	return base
}

func (p *Provider) Name() string { return p.name }

// Client returns the streaming client so tests can prove it stays distinct
// from the bounded unary client.
func (p *Provider) Client() *http.Client { return p.stream }

func (p *Provider) Models(ctx context.Context) ([]provider.Model, error) {
	accounts, drainErr := p.pool.AvailableForModel(p.store, "")
	lastErr := drainErr
	for _, account := range accounts {
		tokens := p.tokenManager(account)
		c, err := tokens.EnsureFreshToken(ctx)
		if err == nil {
			var ids []string
			ids, err = p.fetchModels(ctx, c.AccessToken, c.ProjectID)
			if err != nil && isAuthError(err) && c.RefreshToken != "" {
				if fresh, refErr := tokens.ForceRefreshToken(ctx, c.AccessToken); refErr == nil {
					c = fresh
					ids, err = p.fetchModels(ctx, c.AccessToken, c.ProjectID)
				}
			}
			if err == nil {
				models := make([]provider.Model, 0, len(ids))
				for _, id := range ids {
					models = append(models, provider.Model{ID: id, Name: id, Capabilities: provider.CapabilitiesFor("antigravity", id)})
				}
				return models, nil
			}
		}
		lastErr = err
		p.pool.MarkFailed(account, "", err)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("antigravity: not authenticated")
	}
	return nil, lastErr
}

func (p *Provider) Test(ctx context.Context) provider.TestResult {
	start := time.Now()
	_, err := p.Models(ctx)
	res := provider.TestResult{LatencyMS: time.Since(start).Milliseconds()}
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.OK = true
	return res
}

// ChatCompletion dispatches one generation. Antigravity encodes effort in the
// upstream model id itself, so the base model plus req.Effort are mapped back to
// the suffixed id (gemini-3.7-flash + high → gemini-3.7-flash-high) before any
// upstream call; req.Model keeps the base for logs and reply ids.
func (p *Provider) ChatCompletion(ctx context.Context, req provider.ChatRequest, w http.ResponseWriter) error {
	upstreamModel := effort.Apply(req.Model, req.Effort)
	accounts, drainErr := p.pool.AvailableForModel(p.store, upstreamModel)
	if len(accounts) == 0 {
		if drainErr != nil {
			return drainErr
		}
		return fmt.Errorf("antigravity: not authenticated")
	}
	var lastErr error
	for _, account := range accounts {
		attempt := provider.NewStreamingAttemptWriter(w, req.Stream)
		lastErr = p.chatWithAccount(ctx, req, upstreamModel, account, attempt)
		if lastErr == nil {
			return attempt.Commit(w)
		}
		if attempt.Committed() {
			return lastErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p.pool.MarkFailed(account, upstreamModel, lastErr)
	}
	return lastErr
}

func (p *Provider) chatWithAccount(ctx context.Context, req provider.ChatRequest, upstreamModel string, account provider.Credentials, w http.ResponseWriter) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	tokens := p.tokenManager(account)
	c, err := tokens.EnsureFreshToken(ctx)
	if err != nil {
		return err
	}
	// Armed after token refresh so the idle window covers the generation
	// exchange only, not credential work.
	guard := provider.NewIdleGuard(p.idle, provider.StreamBudget(p.streamTimeout, req.Stream), func() { cancel(provider.ErrUpstreamStall) })
	defer guard.Stop()
	resp, respErr := p.sendStreamRequest(ctx, c, req, upstreamModel)
	firstClosed := false
	var firstBody io.ReadCloser
	if resp != nil {
		firstBody = resp.Body
		defer func() {
			if !firstClosed {
				firstBody.Close()
			}
		}()
	}
	err = respErr
	if err != nil && isAuthStatus(resp) && c.RefreshToken != "" {
		if fresh, refErr := tokens.ForceRefreshToken(ctx, c.AccessToken); refErr == nil {
			c = fresh
			if resp != nil {
				// Release the first attempt's connection before the retry,
				// exactly once; the deferred close above is the backstop for
				// the paths that never retry.
				resp.Body.Close()
				firstClosed = true
			}
			resp, respErr = p.sendStreamRequest(ctx, c, req, upstreamModel)
			err = respErr
			if resp != nil {
				defer resp.Body.Close()
			}
		} else {
			return refErr
		}
	}
	if err != nil {
		return guard.Err(err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		snippet := provider.UpstreamSnippet(resp.Body)
		err := newRateLimitError(resp.Header, snippet)
		log.Printf("[rate-limited] provider=%q account=%q model=%q retry-after=%s cooldown=%s upstream=%q",
			p.name, rateLimitAccountLabel(account), upstreamModel, retryAfterLabel(resp.Header), err.(*rateLimitError).Cooldown().Round(time.Second), err.(*rateLimitError).detail)
		return err
	}

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= http.StatusBadRequest {
			// One warning per upstream error response; the client-facing
			// message stays status-only because upstream bodies can embed
			// credentials, so only the redacted snippet goes to the log.
			// 429 already logs above with richer rate-limit detail.
			provider.WarnUpstreamError(p.name, upstreamModel, rateLimitAccountLabel(account), resp.StatusCode, provider.UpstreamSnippet(resp.Body))
		}
		return provider.NewHTTPStatusError(resp.StatusCode, fmt.Sprintf("antigravity: status %d", resp.StatusCode))
	}
	body := guard.Wrap(resp.Body)
	if !req.Stream {
		return p.completeToOpenAI(ctx, body, upstreamModel, account, w)
	}
	return p.streamToOpenAI(ctx, body, account, w)
}

func retryAfterLabel(headers http.Header) string {
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds > 0 {
		return (time.Duration(seconds) * time.Second).String()
	}
	if raw == "" {
		return "absent"
	}
	return "invalid"
}

func rateLimitAccountLabel(account provider.Credentials) string {
	if account.AccountID != "" {
		return account.AccountID
	}
	if account.UserID != "" {
		return account.UserID
	}
	return "configured-account"
}

func (p *Provider) sendStreamRequest(ctx context.Context, c provider.Credentials, req provider.ChatRequest, upstreamModel string) (*http.Response, error) {
	env, err := ToEnvelope(c.ProjectID, upstreamModel, req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	up, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1internal:streamGenerateContent?alt=sse", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	up.Header.Set("Content-Type", "application/json")
	up.Header.Set("Accept", "text/event-stream")
	up.Header.Set("User-Agent", antigravityUserAgent)
	up.Header.Set("X-Goog-Api-Client", antigravityGoogAPI)
	up.Header.Set("Authorization", "Bearer "+c.AccessToken)
	resp, err := provider.ClientFor(p.stream, p.client, req.Stream).Do(up)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		provider.WarnUpstreamError(p.name, req.Model, rateLimitAccountLabel(c), resp.StatusCode, provider.UpstreamSnippet(resp.Body))
		return resp, provider.NewHTTPStatusError(resp.StatusCode, fmt.Sprintf("antigravity: status %d", resp.StatusCode))
	}
	return resp, nil
}

func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "status 401") || strings.Contains(msg, "status 403")
}

func isAuthStatus(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	return resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
}

func (p *Provider) tokenManager(account provider.Credentials) *TokenManager {
	var key string
	if identity := account.Identity(); identity != "" {
		key = p.name + "\x00" + identity
	} else {
		key = p.name + "\x00legacy\x00" + account.RefreshToken
	}
	manager, _ := p.tokens.LoadOrStore(key, NewTokenManager(provider.ScopedStore(p.store, account), p.baseURL))
	return manager.(*TokenManager)
}

func (p *Provider) completeToOpenAI(ctx context.Context, r io.Reader, model string, account provider.Credentials, w http.ResponseWriter) error {
	done, err := aggregateSSE(r)
	if err != nil {
		return err
	}
	done.tokens.Account = account.Identity()
	provider.ReportUsage(ctx, done.tokens)
	message := map[string]any{"role": "assistant", "content": done.text}
	if done.thought != "" {
		message["reasoning_content"] = done.thought
	}
	if len(done.calls) > 0 {
		message["tool_calls"] = done.calls
	}
	usage := done.usage
	if usage == nil {
		usage = map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-" + newRequestID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": done.reason,
		}},
		"usage": usage,
	})
}

// generation is one finished Gemini stream, folded into the OpenAI message
// shape. reason is already in the OpenAI vocabulary. tokens is present only
// when a frame carried usageMetadata; the usage map is what the client sees
// and is filled with zeros when the upstream omitted it.
type generation struct {
	text    string
	thought string
	calls   []any
	reason  string
	usage   map[string]any
	tokens  provider.TokenUsage
}

func aggregateSSE(r io.Reader) (generation, error) {
	var text, thought strings.Builder
	var calls []any
	var done generation
	finished := false
	err := scanSSE(r, func(body geminiBody) error {
		chunkText, chunkThought, chunkCalls := body.content(len(calls))
		text.WriteString(chunkText)
		thought.WriteString(chunkThought)
		calls = append(calls, chunkCalls...)
		if reason := body.finishReason(); reason != "" {
			finished = true
			done.reason = finishReason(reason, len(calls))
		}
		if usage := body.tokenUsage(); usage.Present {
			done.usage = body.usageMap()
			done.tokens = usage
		}
		return nil
	})
	if err != nil {
		return generation{}, err
	}
	done.text = text.String()
	done.thought = thought.String()
	done.calls = calls
	// A feed that closes after content is the answer the client already has.
	// Closing with no content at all is a failure, not an empty completion.
	if !finished {
		if done.text == "" && done.thought == "" && len(done.calls) == 0 {
			return generation{}, errors.New("antigravity: incomplete SSE response")
		}
		done.reason = finishReason("", len(done.calls))
	}
	return done, nil
}

func (p *Provider) streamToOpenAI(ctx context.Context, r io.Reader, account provider.Credentials, w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	finished := false
	produced := false
	var usage provider.TokenUsage
	calls := 0
	err := scanSSE(r, func(body geminiBody) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		out, done, callsInFrame, err := frameToSSE(body, calls)
		if err != nil {
			return err
		}
		calls += callsInFrame
		if sample := body.tokenUsage(); sample.Present {
			usage = sample
		}
		if done {
			finished = true
		}
		if len(out) == 0 {
			return nil
		}
		produced = true
		if _, err := w.Write(out); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Content already delivered is the answer. Only a stream that produced
	// nothing and never finished is a failure the combo can retry.
	if !finished && !produced {
		return errors.New("antigravity: incomplete SSE response")
	}
	usage.Account = account.Identity()
	provider.ReportUsage(ctx, usage)
	if !finished {
		reason := "stop"
		if calls > 0 {
			reason = "tool_calls"
		}
		record, err := sseChunk(map[string]any{}, reason, nil)
		if err != nil {
			return err
		}
		if _, err := w.Write(record); err != nil {
			return err
		}
	}
	if _, err := w.Write([]byte("data: [DONE]\n\n")); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// scanSSE walks the data lines of a Gemini SSE feed and hands each decoded
// frame to consume. A line that is not a data frame is skipped. The decode
// happens once per frame.
func scanSSE(r io.Reader, consume func(geminiBody) error) error {
	scanner := bufio.NewScanner(r)
	bufp := sseBufferPool.Get().(*[]byte)
	defer sseBufferPool.Put(bufp)
	scanner.Buffer((*bufp)[:0], maxSSELine)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		body, err := parseGeminiFrame([]byte(line))
		if err != nil {
			return err
		}
		if err := consume(body); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func init() {
	provider.Register("antigravity", func(cfg provider.Config, store provider.CredStore) provider.Provider {
		return New(cfg, store)
	})
}
