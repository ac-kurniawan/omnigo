package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// ErrUpstreamStall reports that a streaming upstream stopped making progress
// within its bounds: it went silent past the idle timeout, or the whole
// generation outlived the stream timeout. Either way it is an upstream fault,
// so combo routing drains the target and fails over. The bound that tripped is
// named in the error returned by IdleGuard.Err.
var ErrUpstreamStall = errors.New("upstream stalled")

// StreamClient returns a client with no wall-clock deadline, for streaming
// generations. Total generation time cannot bound a stream: a long answer and
// a dead connection look identical to a clock. IdleGuard bounds post-first-byte
// silence instead, and its stream budget bounds a generation that never
// finishes — prefill silence included.
//
// The transport disables HTTP/2 multiplexing. A healthy multiplexed connection
// carries every stream to one host at once, so one silent stream holds the
// connection's flow-control window and stalls its siblings; over HTTP/1.1 each
// in-flight stream has its own connection, and a released one goes back to the
// shared pool for the next request instead of paying a fresh handshake.
func StreamClient(client *http.Client) *http.Client {
	if client == nil {
		return &http.Client{Transport: &isolatedTransport{}}
	}
	return &http.Client{
		Transport:     &isolatedTransport{base: client.Transport},
		CheckRedirect: client.CheckRedirect,
		Jar:           client.Jar,
	}
}

// maxIsolatedIdleConns bounds the HTTP/1.1 connections this process parks per
// host for streaming. The shared transport's own cap counts multiplexed
// streams, so it does not bound these.
const maxIsolatedIdleConns = 100

type isolatedTransport struct {
	base http.RoundTripper
}

// streamTransports holds one HTTP/1.1 clone of a base transport per base
// transport, so every streaming client in the process draws from one pool.
var streamTransports sync.Map

func (t *isolatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return isolatedFor(base).RoundTrip(req)
}

// isolatedFor returns the HTTP/1.1 clone of base. A transport that cannot be
// cloned is used as is.
func isolatedFor(base http.RoundTripper) http.RoundTripper {
	transport, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	if shared, ok := streamTransports.Load(base); ok {
		return shared.(*http.Transport)
	}
	dedicated := transport.Clone()
	dedicated.ForceAttemptHTTP2 = false
	// Clone copies the ALPN list that configuring HTTP/2 installed on the
	// base. Leaving "h2" there makes the clone advertise HTTP/2 while it
	// speaks HTTP/1.1, and an upstream that picks h2 answers with SETTINGS
	// frames the HTTP/1.1 reader reports as a malformed response.
	if dedicated.TLSClientConfig != nil {
		dedicated.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	dedicated.MaxIdleConnsPerHost = maxIsolatedIdleConns
	shared, loaded := streamTransports.LoadOrStore(base, dedicated)
	if loaded {
		// A concurrent caller won the race; keep only its transport so the
		// loser's connections do not stay parked for the life of the process.
		dedicated.CloseIdleConnections()
	}
	return shared.(*http.Transport)
}

// CloseStreamIdleConnections drains every streaming pool. Shutdown calls it
// alongside the shared transport's close, since these are separate pools.
func CloseStreamIdleConnections() {
	streamTransports.Range(func(_, value any) bool {
		if transport, ok := value.(*http.Transport); ok {
			transport.CloseIdleConnections()
		}
		return true
	})
}

// StreamBudget returns the total wall-clock budget for one generation: the
// configured stream timeout when streaming, and 0 (unbounded) otherwise, since
// a buffered exchange is already bounded by its client timeout. A non-positive
// total leaves a stream unbounded, so only post-first-byte silence is bounded.
func StreamBudget(total time.Duration, streaming bool) time.Duration {
	if !streaming {
		return 0
	}
	return total
}

// ClientFor selects the transport client for a request. Only a stream may run
// without a wall-clock deadline: a non-streaming response is bounded by its
// configured timeout, and a trickling upstream must not hold the request (and
// a concurrency slot) open indefinitely.
func ClientFor(stream, buffered *http.Client, streaming bool) *http.Client {
	if streaming {
		return stream
	}
	return buffered
}

// IdleGuard cancels a generation that stops making progress: the upstream went
// silent for longer than idle, or the whole generation outlived budget (when
// budget is positive). Silence alone cannot bound a stream that trickles bytes
// forever; a budget can, while leaving a long generation free of a wall-clock
// cap. Wrap the response body with Wrap, then Stop the guard once the body is
// closed. A nil cancel disables the guard, a non-positive idle disables the
// silence bound, and a non-positive budget disables the total bound.
//
// The idle bound arms at the first byte, not at construction: prefill of a
// large prompt is silent by nature, and silence before the first byte is
// progress still being made, not a stall. The budget — armed at construction —
// is the bound that ends a generation that never reaches its first byte.
type IdleGuard struct {
	idle   time.Duration
	budget time.Duration
	cancel context.CancelFunc

	mu       sync.Mutex
	last     time.Time
	timer    *time.Timer
	total    *time.Timer
	stallErr error
	// started records whether any byte has arrived; the idle timer stays
	// disarmed until then (see the type comment).
	started bool
}

func NewIdleGuard(idle, budget time.Duration, cancel context.CancelFunc) *IdleGuard {
	g := &IdleGuard{idle: idle, budget: budget, cancel: cancel, last: time.Now()}
	if cancel == nil {
		return g
	}
	if idle > 0 {
		// The timer exists so touch has something to reset, but it stays
		// disarmed until the first byte arrives.
		g.timer = time.AfterFunc(idle, g.onIdle)
		g.timer.Stop()
	}
	if budget > 0 {
		g.total = time.AfterFunc(budget, g.onBudget)
	}
	return g
}

func (g *IdleGuard) onIdle() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stallErr != nil {
		return
	}
	if !g.started {
		// Fired before the first byte (armed-then-stopped race at
		// construction): prefill silence is not a stall, and the countdown
		// stays disarmed until touch arms it at the first byte.
		return
	}
	// Data may have arrived between the fire and this lock; recheck instead of
	// trusting the timer alone.
	if time.Since(g.last) < g.idle {
		g.timer.Reset(g.idle)
		return
	}
	g.stall(fmt.Errorf("%w: no data within %s", ErrUpstreamStall, g.idle))
}

func (g *IdleGuard) onBudget() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stallErr != nil {
		return
	}
	g.stall(fmt.Errorf("%w: generation exceeded %s", ErrUpstreamStall, g.budget))
}

// stall records cause and cancels the generation. Callers hold g.mu.
func (g *IdleGuard) stall(cause error) {
	g.stallErr = cause
	g.cancel()
}

func (g *IdleGuard) touch() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stallErr != nil || g.timer == nil {
		return
	}
	// A fast stream resets the timer many times a second. Skip the runtime
	// reset until the countdown has run past its halfway point; a stall still
	// fires after a full idle of silence, and onIdle rechecks a late timer.
	if !g.started {
		// First byte: arm the countdown. The prefill silence before it was
		// bounded by the budget, not by idle.
		g.started = true
		g.last = time.Now()
		g.timer.Reset(g.idle)
		return
	}
	if since := time.Since(g.last); since < g.idle/2 {
		return
	}
	g.last = time.Now()
	g.timer.Reset(g.idle)
}

// Wrap restarts the idle countdown whenever bytes arrive from r.
func (g *IdleGuard) Wrap(r io.Reader) io.Reader {
	if g.timer == nil && g.total == nil {
		return r
	}
	return &idleReader{reader: r, guard: g}
}

// Stop releases the timers once the response body is no longer read.
func (g *IdleGuard) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timer != nil {
		g.timer.Stop()
	}
	if g.total != nil {
		g.total.Stop()
	}
}

// Stalled reports whether the guard canceled the generation.
func (g *IdleGuard) Stalled() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stallErr != nil
}

// Err reports the stall this guard caused, naming the bound that tripped,
// instead of the bare context cancellation the caller observed, so a dead
// upstream is never reported as a cancelled client.
func (g *IdleGuard) Err(err error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil && g.stallErr != nil {
		return g.stallErr
	}
	return err
}

type idleReader struct {
	reader io.Reader
	guard  *IdleGuard
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.guard.touch()
	}
	if err != nil && r.guard.Stalled() {
		// The cancel that aborted this read was ours, so report the stall
		// rather than a bare context cancellation.
		return n, r.guard.Err(err)
	}
	return n, err
}
