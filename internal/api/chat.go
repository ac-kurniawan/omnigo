package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/auth"
	"github.com/ac-kurniawan/omnigo/internal/cache"
	"github.com/ac-kurniawan/omnigo/internal/combo"
	"github.com/ac-kurniawan/omnigo/internal/config"
	"github.com/ac-kurniawan/omnigo/internal/effort"
	"github.com/ac-kurniawan/omnigo/internal/provider"
)

func handleChat(getCfg func() *config.Config, registry *providerRegistry, tracker *combo.Tracker, m Metrics, responseCache cache.CacheBackend) http.HandlerFunc {
	metrics := orNoop(m)
	return func(w http.ResponseWriter, r *http.Request) {
		startTime := time.Now()
		tc := NewTraceContext(r.Header.Get("traceparent"))
		r = r.WithContext(WithTraceContext(r.Context(), tc))
		w.Header().Set("traceparent", tc.Traceparent())

		r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			var maxBytesError *http.MaxBytesError
			if errors.As(err, &maxBytesError) {
				writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		parsed := provider.ParseBody(raw)
		if parsed == nil {
			writeError(w, http.StatusBadRequest, "model is required")
			return
		}
		model, _ := parsed["model"].(string)
		if model == "" {
			writeError(w, http.StatusBadRequest, "model is required")
			return
		}
		stream, _ := parsed["stream"].(bool)
		msgs := messagesFromParsed(parsed)
		cfg := getCfg()
		req := provider.ChatRequest{Model: model, Stream: stream, Messages: msgs, Raw: raw, Parsed: parsed}
		captureGen := CaptureGeneration(cfg)

		cb, comboOK := config.FindCombo(cfg, model)

		cacheable := responseCache != nil && cfg != nil && cfg.Cache.EnabledOrDefault() && !cacheBypass(r, parsed, stream, comboOK)
		if comboOK {
			runCombo(chatResponder{dst: w}, r, cfg, registry, cb, req, tracker, tc, startTime, metrics, captureGen)
			return
		}
		if !cacheable {
			serveDirect(w, r, cfg, registry, req, model, metrics, startTime, tc, captureGen)
			return
		}

		p, provName, resolvedModel, level, ok := resolveDirect(cfg, registry, model)
		if !ok {
			writeError(w, http.StatusNotFound, "model not found: "+model)
			return
		}
		req.Model = resolvedModel
		req.Effort = level
		// display is the id the caller selected: base model plus effort. Every
		// label and the cache key use it so two efforts of one model never
		// share a cached response or a metrics series.
		display := effort.Apply(resolvedModel, level)
		caller := auth.CallerFrom(r.Context())
		normal, hashable := cacheMessages(msgs)
		temp, maxTokens, deterministic := cacheParams(parsed)
		if caller == nil || caller.ID() == "" || !hashable || !deterministic {
			serveResolved(w, r, p, provName, display, req, metrics, startTime, tc, captureGen)
			return
		}
		key, keyErr := cache.ComputeCacheKey(caller.ID(), provName, display, normal, temp, maxTokens)
		if keyErr != nil {
			serveResolved(w, r, p, provName, display, req, metrics, startTime, tc, captureGen)
			return
		}
		cached, getErr := responseCache.Get(r.Context(), key)
		if getErr == nil {
			w.Header().Set("X-Cache", "HIT")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(cached)
			metrics.RecordCacheHit(r.Context(), display)
			return
		}
		if !errors.Is(getErr, cache.ErrNotFound) && !errors.Is(getErr, cache.ErrExpired) {
			serveResolved(w, r, p, provName, display, req, metrics, startTime, tc, captureGen)
			return
		}

		metrics.RecordCacheMiss(r.Context(), display)
		attempt := newBufferedResponseWriter(w, false, false)
		attempt.Header().Set("X-Cache", "MISS")
		if tp := w.Header().Get("traceparent"); tp != "" {
			attempt.Header().Set("traceparent", tp)
		}
		SetTelemetryHeaders(attempt, tc, provName, display, startTime)
		start := time.Now()
		cap, providerCtx, providerWriter := trackAttempt(r.Context(), metrics, provName, display, "", attempt, captureGen)
		providerErr := p.ChatCompletion(providerCtx, req, providerWriter)
		// Snapshot before finish: a successful finish commits (copies the
		// headers, resets the buffer), so caching afterwards would store
		// empty bytes and lose X-Cache.
		body := append([]byte(nil), attempt.body.Bytes()...)
		status := attempt.status
		err = finishAttempt(attempt, providerErr)
		clientGone := r.Context().Err() != nil
		result := classifyProviderError(err, attempt.Committed(), clientGone)
		metrics.RecordProviderRequest(r.Context(), provName, display, result)
		metrics.RecordGeneration(r.Context(), generationFrom(start, time.Now(), "chat", provName, display, "", cap, result, req, captureGen))
		if err != nil {
			if !attempt.Committed() {
				mergeHeader(w.Header(), attempt.Header())
				writeProviderError(w, err)
			}
			return
		}
		if status == http.StatusOK && len(body) > 0 && r.Context().Err() == nil {
			_ = responseCache.Set(context.WithoutCancel(r.Context()), key, body, cfg.Cache.ParsedTTL())
		}
	}
}

func serveDirect(w http.ResponseWriter, r *http.Request, cfg *config.Config, registry *providerRegistry, req provider.ChatRequest, model string, metrics Metrics, startTime time.Time, tc *TraceContext, capture bool) {
	p, provName, resolvedModel, level, ok := resolveDirect(cfg, registry, model)
	if !ok {
		writeError(w, http.StatusNotFound, "model not found: "+model)
		return
	}
	req.Model = resolvedModel
	req.Effort = level
	serveResolved(w, r, p, provName, effort.Apply(resolvedModel, level), req, metrics, startTime, tc, capture)
}

// serveResolved dispatches one resolved direct target. req.Model is the base id
// the provider sends; display is the id the caller asked for (base plus effort)
// and is what telemetry, metrics, and generation records name.
func serveResolved(w http.ResponseWriter, r *http.Request, p provider.Provider, provName, display string, req provider.ChatRequest, metrics Metrics, startTime time.Time, tc *TraceContext, capture bool) {
	if req.Stream {
		SetTelemetryHeaders(w, tc, provName, display, startTime)
		// Providers stream straight to the client on this path, so a late failure
		// must not be answered with a fresh JSON error envelope: the SSE body is
		// already on the wire and the object would be parsed as a bad frame.
		tracked := &commitTracker{ResponseWriter: w}
		start := time.Now()
		cap, providerCtx, providerWriter := trackAttempt(r.Context(), metrics, provName, display, "", tracked, capture)
		providerErr := p.ChatCompletion(providerCtx, req, providerWriter)
		result := classifyProviderError(providerErr, tracked.committed, r.Context().Err() != nil)
		metrics.RecordProviderRequest(r.Context(), provName, display, result)
		metrics.RecordGeneration(r.Context(), generationFrom(start, time.Now(), "chat", provName, display, "", cap, result, req, capture))
		if providerErr != nil && !tracked.committed {
			writeProviderError(w, providerErr)
		} else if providerErr != nil && r.Context().Err() == nil {
			writeStreamError(w, sanitizeFailure(providerErr))
		}
		return
	}
	// Non-streaming: buffer through the attempt writer so the same empty /
	// malformed / oversized checks as the combo path apply, cache disabled
	// or not. A committed reply is left alone; anything else is a clean 502.
	attempt := newBufferedResponseWriter(w, false, false)
	SetTelemetryHeaders(attempt, tc, provName, display, startTime)
	if tp := w.Header().Get("traceparent"); tp != "" {
		attempt.Header().Set("traceparent", tp)
	}
	start := time.Now()
	cap, providerCtx, providerWriter := trackAttempt(r.Context(), metrics, provName, display, "", attempt, capture)
	providerErr := p.ChatCompletion(providerCtx, req, providerWriter)
	err := finishAttempt(attempt, providerErr)
	result := classifyProviderError(err, attempt.Committed(), r.Context().Err() != nil)
	metrics.RecordProviderRequest(r.Context(), provName, display, result)
	metrics.RecordGeneration(r.Context(), generationFrom(start, time.Now(), "chat", provName, display, "", cap, result, req, capture))
	if err != nil && !attempt.Committed() {
		writeProviderError(w, err)
	}
}

// mergeHeader copies headers without clearing the destination first.
func mergeHeader(dst, src http.Header) {
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
}

func messagesFromParsed(parsed map[string]any) []provider.Message {
	rawMessages, ok := parsed["messages"].([]any)
	if !ok {
		return nil
	}
	messages := make([]provider.Message, 0, len(rawMessages))
	for _, raw := range rawMessages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := message["role"].(string)
		messages = append(messages, provider.Message{Role: role, Content: message["content"]})
	}
	return messages
}

func cacheMessages(msgs []provider.Message) ([]cache.NormalMessage, bool) {
	if msgs == nil {
		return nil, true
	}
	out := make([]cache.NormalMessage, 0, len(msgs))
	for _, msg := range msgs {
		content, ok := msg.Content.(string)
		if !ok {
			return nil, false
		}
		out = append(out, cache.NormalMessage{Role: msg.Role, Content: content})
	}
	return out, true
}

func cacheParams(parsed map[string]any) (temp float64, maxTokens int, deterministic bool) {
	if value, present := parsed["temperature"]; present {
		number, ok := value.(json.Number)
		if !ok {
			return 0, 0, false
		}
		parsedTemp, err := number.Float64()
		if err != nil || parsedTemp != 0 {
			return 0, 0, false
		}
	}
	if value, present := parsed["max_tokens"]; present {
		number, ok := value.(json.Number)
		if !ok {
			return 0, 0, false
		}
		parsedMaxTokens, err := number.Int64()
		if err != nil || parsedMaxTokens < int64(minInt()) || parsedMaxTokens > int64(maxInt()) {
			return 0, 0, false
		}
		maxTokens = int(parsedMaxTokens)
	}
	return 0, maxTokens, true
}

func minInt() int { return -int(^uint(0)>>1) - 1 }

func maxInt() int { return int(^uint(0) >> 1) }

func cacheExactPayload(parsed map[string]any) bool {
	for key := range parsed {
		switch key {
		case "model", "messages", "temperature", "max_tokens", provider.OpenAIBodyCacheKey():
		default:
			return false
		}
	}
	return true
}

func cacheExactMessages(raw any) bool {
	if raw == nil {
		return true
	}
	messages, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, rawMessage := range messages {
		message, ok := rawMessage.(map[string]any)
		if !ok {
			return false
		}
		for key := range message {
			switch key {
			case "role", "content":
			default:
				return false
			}
		}
	}
	return true
}

func cacheBypass(r *http.Request, parsed map[string]any, stream bool, combo bool) bool {
	if !cacheExactPayload(parsed) {
		return true
	}
	if !cacheExactMessages(parsed["messages"]) {
		return true
	}
	if combo || stream {
		return true
	}
	if _, _, deterministic := cacheParams(parsed); !deterministic {
		return true
	}
	if tools, ok := parsed["tools"]; ok && tools != nil {
		list, isList := tools.([]any)
		if !isList || len(list) > 0 {
			return true
		}
	}
	if choice, ok := parsed["tool_choice"]; ok && choice != nil {
		return true
	}
	rawMessages, ok := parsed["messages"].([]any)
	if ok {
		for _, raw := range rawMessages {
			message, isMap := raw.(map[string]any)
			if !isMap {
				return true
			}
			role, roleOK := message["role"].(string)
			if !roleOK || strings.TrimSpace(role) == "" || role == "tool" || role == "function" {
				return true
			}
			if _, isString := message["content"].(string); !isString && message["content"] != nil {
				return true
			}
		}
	}
	if cacheControlNoCache(r.Header.Get("Cache-Control")) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Bypass-Cache")), "true") {
		return true
	}
	if _, hashable := cacheMessages(messagesFromParsed(parsed)); !hashable {
		return true
	}
	return false
}

func cacheControlNoCache(header string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "no-cache") {
			return true
		}
	}
	return false
}

// splitEffort separates a "<model>|<level>" direct target into its base model
// and reasoning effort. The pipe never appears in a model id; an unknown level
// leaves the string whole so resolution reports it as an unknown model rather
// than silently dropping the level the caller asked for.
func splitEffort(model string) (string, string) {
	base, level, ok := strings.Cut(model, "|")
	if !ok || base == "" || !effort.Level(level) {
		return model, ""
	}
	return base, level
}

// resolveDirect resolves a direct model reference. A "<model>|<level>" suffix is
// stripped before the catalog lookup: the level is a request-time choice, not
// part of the id the provider lists.
func resolveDirect(cfg *config.Config, registry *providerRegistry, model string) (provider.Provider, string, string, string, bool) {
	model, level := splitEffort(model)
	if i := strings.Index(model, "/"); i > 0 {
		provName := model[:i]
		modelID := model[i+1:]
		for _, pc := range cfg.Providers {
			if pc.Name != provName {
				continue
			}
			if pc.Disabled || !pc.HasModel(modelID) || pc.IsModelDisabled(modelID) {
				return nil, "", "", "", false
			}
			p, ok := registry.Get(cfg, pc.Name)
			if !ok {
				return nil, "", "", "", false
			}
			return p, pc.Name, modelID, level, true
		}
	}
	for _, pc := range cfg.Providers {
		if pc.Disabled {
			continue
		}
		for _, m := range pc.Models {
			if m != model {
				continue
			}
			if pc.IsModelDisabled(model) {
				return nil, "", "", "", false
			}
			p, ok := registry.Get(cfg, pc.Name)
			if !ok {
				return nil, "", "", "", false
			}
			return p, pc.Name, model, level, true
		}
	}
	return nil, "", "", "", false
}

// chatResponder is the chat wire: each attempt buffers until it can prove the
// upstream answered, then streams through, and a committed failure is reported
// as the SSE error event chat clients already understand.
type chatResponder struct {
	dst http.ResponseWriter
}

func (c chatResponder) attempt(stream, failover bool) http.ResponseWriter {
	return newBufferedResponseWriter(c.dst, stream, failover)
}

func (c chatResponder) onCommittedFailure(message string) {
	writeStreamError(c.dst, message)
}

func (c chatResponder) writer() http.ResponseWriter {
	return c.dst
}

// responder owns how one dispatch attempt reaches the client. The combo loops
// stay wire-agnostic: chat streams Chat Completions frames, the Responses
// endpoint synthesizes the Responses event lifecycle instead.
type responder interface {
	// attempt returns the writer for one dispatch. failover reports whether
	// another target can still take over, which decides whether the attempt
	// buffers until a reply arrives or forwards from the first upstream frame.
	attempt(stream, failover bool) http.ResponseWriter
	onCommittedFailure(message string)
	writer() http.ResponseWriter
}

// hasTargetAfter reports whether the chain still has a target to fail over to
// once t fails. Only the last target of a chain has none, and that is what lets
// its attempt forward the stream instead of buffering for a failover that
// cannot happen.
//
// Targets are values, so the same provider/model can be listed twice; the chain
// walks them in order, so the position to ask about is how many dispatches have
// already run, not the first entry that compares equal. Counting can only
// over-estimate what is left (the engine may skip a drained target), and
// over-estimating keeps the attempt buffering, which is the safe direction.
func hasTargetAfter(total, dispatched int) bool {
	return dispatched < total-1
}

// finisher is the attempt writer that can prove whether the upstream answered.
// Every responder attempt implements it.
type finisher interface {
	finish(err error) error
}

func finishAttempt(attempt http.ResponseWriter, providerErr error) error {
	if f, ok := attempt.(finisher); ok {
		return f.finish(providerErr)
	}
	return providerErr
}

func runCombo(responder responder, r *http.Request, cfg *config.Config, registry *providerRegistry, cb config.Combo, req provider.ChatRequest, tracker *combo.Tracker, tc *TraceContext, startTime time.Time, metrics Metrics, capture bool) {
	// A smart combo decides first, then delegates to the destination combo's
	// own chain, which owns the failover. The strategy of the destination
	// combo is what runs; the smart combo contributes only the choice.
	if cb.IsSmart() {
		runSmartCombo(responder, r, cfg, registry, cb, req, tracker, tc, startTime, metrics, capture)
		return
	}
	c := combo.Combo{
		Name:     cb.Name,
		Strategy: cb.Strategy,
		Tracker:  tracker,
		DrainTTL: cb.ParsedDrainTTL(),
		Timeout:  cb.ParsedTimeout(),
	}
	for _, t := range cb.Targets {
		c.Targets = append(c.Targets, combo.Target{Provider: t.Provider, Model: t.Model, Effort: t.Effort})
	}
	dispatch := runTarget(responder, r, cfg, registry, req, tracker, tc, startTime, metrics, capture, cb.Name, cb.Strategy, cb.ParsedDrainTTL())
	responseCommitted := false
	dispatched := 0
	_, err := c.Run(r.Context(), func(ctx context.Context, t combo.Target) error {
		failover := hasTargetAfter(len(c.Targets), dispatched)
		dispatched++
		committed, err := dispatch(ctx, t, failover)
		responseCommitted = committed || responseCommitted
		return err
	})
	attemptResult := resultSuccess
	if err != nil {
		attemptResult = resultFailure
	}
	metrics.RecordCombinationAttempt(r.Context(), cb.Name, attemptResult)
	if err != nil && !responseCommitted {
		writeProviderError(responder.writer(), err)
	}
}

// runTarget builds the dispatch closure a combo chain runs for every target.
// One definition serves a plain combo and a smart combo's resolved chain, so
// availability checks, telemetry, generation records, and the committed-stream
// failure rules cannot drift between them.
//
// The returned closure reports whether the response reached the client: a
// committed attempt ends the chain because no target can replace bytes the
// client already has.
func runTarget(responder responder, r *http.Request, cfg *config.Config, registry *providerRegistry, req provider.ChatRequest, tracker *combo.Tracker, tc *TraceContext, startTime time.Time, metrics Metrics, capture bool, comboName, strategy string, drainTTL time.Duration) func(ctx context.Context, t combo.Target, failover bool) (bool, error) {
	return func(ctx context.Context, t combo.Target, failover bool) (bool, error) {
		// display is the id the operator selected: base model plus effort, the
		// same string the old suffixed encoding used. Metrics and generation
		// records keep it so series stay continuous.
		display := effort.Apply(t.Model, t.Effort)
		p, ok := providerForName(cfg, registry, t.Provider)
		if !ok {
			metrics.RecordProviderRequest(ctx, t.Provider, display, resultUnavailable)
			return false, fmt.Errorf("unknown provider: %s", t.Provider)
		}
		for _, pc := range cfg.Providers {
			if pc.Name == t.Provider && pc.IsModelDisabled(t.Model) {
				metrics.RecordProviderRequest(ctx, t.Provider, display, resultUnavailable)
				return false, fmt.Errorf("model %q is disabled on provider %q", t.Model, t.Provider)
			}
		}
		// A copy per target: every dispatch needs its own model id and effort,
		// and the parsed body and raw bytes stay shared.
		request := req
		request.Model = t.Model
		request.Effort = t.Effort
		attempt := responder.attempt(request.Stream, failover)
		SetTelemetryHeaders(attempt, tc, t.Provider, display, startTime)
		start := time.Now()
		cap, providerCtx, providerWriter := trackAttempt(ctx, metrics, t.Provider, display, comboName, attempt, capture)
		providerErr := p.ChatCompletion(providerCtx, request, providerWriter)
		err := finishAttempt(attempt, providerErr)
		// The generation span carries the attempt's real outcome: a committed
		// stream that then failed is a stream failure, not a success.
		genResult := classifyProviderError(err, errors.Is(err, errResponseCommitted), r.Context().Err() != nil)
		metrics.RecordGeneration(ctx, generationFrom(start, time.Now(), "chat", t.Provider, display, comboName, cap, genResult, request, capture))
		if errors.Is(err, errResponseCommitted) {
			// A client abort mid-stream cancels the request context; that is not
			// an upstream fault, so the target stays healthy. A deadline this
			// process imposed on the attempt is not one either. A stalled
			// upstream leaves both contexts alive and is still drained.
			clientGone := r.Context().Err() != nil
			gatewayDeadline := ctx.Err() != nil && !clientGone
			metrics.RecordProviderRequest(ctx, t.Provider, display, classifyProviderError(err, true, clientGone))
			if tracker != nil && strategy != "priority" && !clientGone && !gatewayDeadline {
				tracker.MarkDrained(t, drainTTL, sanitizeFailure(err))
			}
			// The client already has part of the answer and no failover is
			// possible, so say the generation failed instead of ending the
			// stream as if it had completed.
			if request.Stream && !clientGone {
				responder.onCommittedFailure(sanitizeFailure(err))
			}
			return true, nil
		}
		if err != nil {
			metrics.RecordProviderRequest(ctx, t.Provider, display, classifyProviderError(err, false, false))
			return false, sanitizedError{err: err, message: sanitizeFailure(err)}
		}
		metrics.RecordProviderRequest(ctx, t.Provider, display, resultSuccess)
		return false, nil
	}
}

type sanitizedError struct {
	err     error
	message string
}

func (e sanitizedError) Error() string {
	return e.message
}

func (e sanitizedError) Unwrap() error {
	return e.err
}

func (e sanitizedError) DrainReason() string {
	return e.message
}

func sanitizeFailure(err error) string {
	if err == nil {
		return "upstream failure"
	}
	// Upstream error text can embed credentials; the shared redactor covers
	// key=value pairs, URL userinfo, and Bearer/sk- shapes.
	return provider.RedactCredentials(err.Error())
}

func providerForName(cfg *config.Config, registry *providerRegistry, name string) (provider.Provider, bool) {
	for _, pc := range cfg.Providers {
		if pc.Name == name {
			if pc.Disabled {
				return nil, false
			}
			return registry.Get(cfg, name)
		}
	}
	return nil, false
}

// writeProviderError maps a provider failure to a client response. Gateway-side
// saturation is a 429 with Retry-After; everything else is a 502. Messages are
// sanitized because upstream errors can embed credentials.
func writeProviderError(w http.ResponseWriter, err error) {
	msg := sanitizeFailure(err)
	if errors.Is(err, combo.ErrComboTimeout) || errors.Is(err, context.DeadlineExceeded) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusGatewayTimeout, msg)
		return
	}
	var busy interface {
		HTTPStatus() int
		RetryAfter() time.Duration
	}
	if errors.As(err, &busy) && busy.HTTPStatus() == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", strconv.Itoa(int(busy.RetryAfter().Seconds())))
		writeError(w, http.StatusTooManyRequests, msg)
		return
	}
	writeError(w, http.StatusBadGateway, msg)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": "invalid_request_error", "code": statusToCode(status)},
	})
}

func statusToCode(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "invalid_api_key"
	case http.StatusNotFound:
		return "model_not_found"
	case http.StatusBadGateway:
		return "upstream_error"
	case http.StatusTooManyRequests:
		return "rate_limit_exceeded"
	case http.StatusGatewayTimeout:
		return "timeout"
	default:
		return "invalid_request_error"
	}
}
