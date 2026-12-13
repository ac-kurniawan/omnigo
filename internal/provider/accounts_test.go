package provider

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type accountTestStore struct {
	accounts []Credentials
}

func (s *accountTestStore) Get() Credentials {
	if len(s.accounts) == 0 {
		return Credentials{}
	}
	return s.accounts[0]
}

func (s *accountTestStore) Put(c Credentials) error { return s.PutAccount(c.Identity(), c) }
func (s *accountTestStore) Accounts() []Credentials { return append([]Credentials(nil), s.accounts...) }
func (s *accountTestStore) PutAccount(identity string, c Credentials) error {
	for i := range s.accounts {
		if s.accounts[i].Identity() == identity {
			s.accounts[i] = c
			return nil
		}
	}
	return errors.New("not found")
}

type accountCooldownError time.Duration

func (e accountCooldownError) Error() string           { return "failed" }
func (e accountCooldownError) Cooldown() time.Duration { return time.Duration(e) }
func (e accountCooldownError) DrainReason() string     { return e.Error() }

func TestAccountPoolPreservesOrderAndCooldown(t *testing.T) {
	now := time.Unix(1_000, 0)
	pool := AccountPool{}
	pool.SetClock(func() time.Time { return now })
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one"}, {AccountID: "two"}}}
	accounts := pool.Available(store)
	if len(accounts) != 2 || accounts[0].AccountID != "one" || accounts[1].AccountID != "two" {
		t.Fatalf("accounts = %+v", accounts)
	}
	pool.MarkFailed(accounts[0], "", accountCooldownError(2*time.Minute))
	accounts, reason := pool.AvailableWithError(store)
	if len(accounts) != 1 || accounts[0].AccountID != "two" {
		t.Fatalf("healthy accounts = %+v", accounts)
	}
	if reason == nil || reason.Error() != "failed" {
		t.Fatalf("reason = %v, want failed", reason)
	}
	withCooldown, ok := reason.(interface{ Cooldown() time.Duration })
	if !ok {
		t.Fatalf("reason type = %T, want cooldown error", reason)
	}
	if withCooldown.Cooldown() != 2*time.Minute {
		t.Fatalf("cooldown = %s, want 2m", withCooldown.Cooldown())
	}
	now = now.Add(2*time.Minute + time.Second)
	accounts, reason = pool.AvailableWithError(store)
	if len(accounts) != 2 || accounts[0].AccountID != "one" {
		t.Fatalf("accounts after cooldown = %+v", accounts)
	}
	if reason != nil {
		t.Fatalf("reason after cooldown = %v, want nil", reason)
	}
}

// A client-side 4xx must not drain the combo target, and that classification
// has to survive the account cooldown: the error the pool hands back while the
// account is cooling reports the original cause, so routing must still see it
// as non-drainable.
func TestAccountPoolKeepsClientErrorClassificationAcrossCooldown(t *testing.T) {
	pool := AccountPool{}
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one"}}}
	accounts, _ := pool.AvailableWithError(store)
	pool.MarkFailed(accounts[0], "", NewHTTPStatusError(http.StatusBadRequest, "antigravity: status 400"))

	healthy, err := pool.AvailableWithError(store)
	if len(healthy) != 0 || err == nil {
		t.Fatalf("healthy = %+v, err = %v; want the account cooled", healthy, err)
	}
	var drainable interface{ Drainable() bool }
	if !errors.As(err, &drainable) {
		t.Fatalf("cooldown error %T does not classify drainability", err)
	}
	if drainable.Drainable() {
		t.Fatalf("4xx cooldown error is drainable: a bad prompt would remove the target for %v", err)
	}
	if err.Error() != "antigravity: status 400" {
		t.Fatalf("reason = %q, want the original cause", err.Error())
	}
}

// The mirror case: an upstream fault must stay drainable so routing fails over.
func TestAccountPoolKeepsUpstreamFaultDrainable(t *testing.T) {
	pool := AccountPool{}
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one"}}}
	accounts, _ := pool.AvailableWithError(store)
	pool.MarkFailed(accounts[0], "", NewHTTPStatusError(http.StatusBadGateway, "antigravity: status 502"))

	_, err := pool.AvailableWithError(store)
	if err == nil {
		t.Fatal("account was not cooled")
	}
	var drainable interface{ Drainable() bool }
	if !errors.As(err, &drainable) {
		t.Fatalf("cooldown error %T does not classify drainability", err)
	}
	if !drainable.Drainable() {
		t.Fatal("upstream fault cooldown error is not drainable: routing would keep a broken target")
	}
}

func TestAttemptWriterStreamingFlushesImmediatelyOn200(t *testing.T) {
	rec := httptest.NewRecorder()
	w := NewStreamingAttemptWriter(rec, true)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)

	// Before write, nothing committed
	if w.Committed() {
		t.Fatal("expected not committed before write")
	}

	// Write chunk and flush
	_, err := w.Write([]byte("data: hello\n\n"))
	if err != nil {
		t.Fatalf("Write error: %v", err)
	}
	w.Flush()

	// Now committed and destination contains data
	if !w.Committed() {
		t.Fatal("expected committed after 200 OK flush")
	}
	if rec.Body.String() != "data: hello\n\n" {
		t.Fatalf("destination body = %q, want %q", rec.Body.String(), "data: hello\n\n")
	}
	if rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("destination Content-Type = %q", rec.Header().Get("Content-Type"))
	}

	// Write next chunk
	_, _ = w.Write([]byte("data: world\n\n"))
	w.Flush()
	if rec.Body.String() != "data: hello\n\ndata: world\n\n" {
		t.Fatalf("destination body after 2nd chunk = %q", rec.Body.String())
	}

	// Final Commit is a no-op when already committed
	if err := w.Commit(rec); err != nil {
		t.Fatalf("Commit error: %v", err)
	}
	if rec.Body.String() != "data: hello\n\ndata: world\n\n" {
		t.Fatalf("destination body after Commit = %q", rec.Body.String())
	}
}

func TestAttemptWriterBuffersOnError(t *testing.T) {
	rec := httptest.NewRecorder()
	w := NewStreamingAttemptWriter(rec, true)
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	w.Flush()

	if w.Committed() {
		t.Fatal("expected NOT committed on 401 error")
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("destination should be empty on error, got %q", rec.Body.String())
	}
}

// A scoped store backed by a plain (non-pooled) store keeps its own copy of the
// credentials, which concurrent refreshes read and write. Reads must never
// observe a torn write: a stale AccessToken makes token managers believe a
// refresh already happened and re-refresh against a rotating token.
func TestScopedStoreConcurrentGetPut(t *testing.T) {
	base := &plainTestStore{}
	s := ScopedStore(base, Credentials{AccessToken: "old", RefreshToken: "r"})

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				got := s.Get()
				if got.AccessToken != "old" && got.AccessToken != "new" {
					t.Errorf("torn read: AccessToken = %q", got.AccessToken)
					return
				}
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				if err := s.Put(Credentials{AccessToken: "new", RefreshToken: "r2"}); err != nil {
					t.Errorf("Put: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

type plainTestStore struct {
	mu    sync.Mutex
	creds Credentials
}

func (s *plainTestStore) Get() Credentials {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creds
}

func (s *plainTestStore) Put(c Credentials) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creds = c
	return nil
}

func TestMarkQuotaDrainedExcludesOnlyNamedIdentity(t *testing.T) {
	now := time.Unix(1_000, 0)
	pool := AccountPool{}
	pool.SetClock(func() time.Time { return now })
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one", Email: "one@example.com"}, {AccountID: "two", Email: "two@example.com"}}}

	pool.MarkQuotaDrained("one:one@example.com", "", 10*time.Minute, "claude-opus-4-6-thinking")

	accounts, reason := pool.AvailableWithError(store)
	if len(accounts) != 1 || accounts[0].AccountID != "two" {
		t.Fatalf("healthy accounts = %+v, want only the undrained account", accounts)
	}
	if reason == nil || reason.Error() != "claude-opus-4-6-thinking" {
		t.Fatalf("reason = %v, want the quota reason", reason)
	}
	drainable, ok := reason.(interface{ Drainable() bool })
	if !ok || !drainable.Drainable() {
		t.Fatalf("quota drain reason = %T, want a drainable error so combos fail over", reason)
	}
}

func TestMarkQuotaDrainedExpiresWithCooldown(t *testing.T) {
	now := time.Unix(1_000, 0)
	pool := AccountPool{}
	pool.SetClock(func() time.Time { return now })
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one", Email: "one@example.com"}}}

	pool.MarkQuotaDrained("one:one@example.com", "", 5*time.Minute, "exhausted")
	if got := pool.Available(store); len(got) != 0 {
		t.Fatalf("accounts while drained = %+v, want none", got)
	}

	now = now.Add(5*time.Minute + time.Second)
	if got := pool.Available(store); len(got) != 1 {
		t.Fatalf("accounts after cooldown = %+v, want the account back", got)
	}
}

func TestMarkQuotaDrainedIgnoresInvalidInput(t *testing.T) {
	pool := AccountPool{}
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one"}}}
	pool.MarkQuotaDrained("one", "", 0, "zero cooldown")
	pool.MarkQuotaDrained("", "", time.Hour, "no identity")
	if got := pool.Available(store); len(got) != 1 {
		t.Fatalf("accounts = %+v, want the account untouched", got)
	}
}

func TestMarkFailed429CoolsOnlyRequestedModel(t *testing.T) {
	now := time.Unix(1_000, 0)
	pool := AccountPool{}
	pool.SetClock(func() time.Time { return now })
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one"}}}
	account := store.Accounts()[0]

	pool.MarkFailed(account, "gemini", NewHTTPStatusError(http.StatusTooManyRequests, "antigravity: rate limited"))

	gemini, geminiErr := pool.AvailableForModel(store, "gemini")
	if len(gemini) != 0 || geminiErr == nil {
		t.Fatalf("gemini accounts = %+v, err = %v; want the failed model cooled", gemini, geminiErr)
	}
	claude, claudeErr := pool.AvailableForModel(store, "claude")
	if len(claude) != 1 || claude[0].AccountID != "one" || claudeErr != nil {
		t.Fatalf("claude accounts = %+v, err = %v; want the other model still available", claude, claudeErr)
	}
}

func TestMarkFailed401CoolsEveryModel(t *testing.T) {
	pool := AccountPool{}
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one"}}}
	account := store.Accounts()[0]

	pool.MarkFailed(account, "gemini", NewHTTPStatusError(http.StatusUnauthorized, "antigravity: status 401"))

	for _, model := range []string{"gemini", "claude"} {
		accounts, err := pool.AvailableForModel(store, model)
		if len(accounts) != 0 || err == nil {
			t.Fatalf("%s accounts = %+v, err = %v; want auth failure to cool every model", model, accounts, err)
		}
	}
}

func TestMarkQuotaDrainedCoolsOnlyNamedModel(t *testing.T) {
	now := time.Unix(1_000, 0)
	pool := AccountPool{}
	pool.SetClock(func() time.Time { return now })
	store := &accountTestStore{accounts: []Credentials{{AccountID: "one", Email: "one@example.com"}}}

	pool.MarkQuotaDrained("one:one@example.com", "gemini", 10*time.Minute, "gemini quota")

	gemini, _ := pool.AvailableForModel(store, "gemini")
	if len(gemini) != 0 {
		t.Fatalf("gemini accounts = %+v, want the drained model cooled", gemini)
	}
	claude, err := pool.AvailableForModel(store, "claude")
	if len(claude) != 1 || err != nil {
		t.Fatalf("claude accounts = %+v, err = %v; want the other model still available", claude, err)
	}
}

// A scoped store must not resurrect an account that was deleted (or replaced
// via re-authentication) after the TokenManager captured it.
func TestScopedStoreDoesNotResurrectRemovedAccount(t *testing.T) {
	acct := Credentials{UserID: "user-1", AccountID: "ws-1", AccessToken: "at-old", RefreshToken: "rt-old"}
	store := &accountTestStore{accounts: []Credentials{acct}}
	scoped := ScopedStore(store, acct)
	if got := scoped.Get(); got.AccessToken != "at-old" {
		t.Fatalf("Get = %+v, want captured account", got)
	}

	// Account deleted from the vault.
	store.accounts = nil
	if got := scoped.Get(); got != (Credentials{}) {
		t.Fatalf("Get after deletion = %+v, want empty", got)
	}

	// Re-authentication under a new identity leaves the old scope empty.
	store.accounts = []Credentials{{UserID: "user-2", AccountID: "ws-2", AccessToken: "at-new", RefreshToken: "rt-new"}}
	if got := scoped.Get(); got != (Credentials{}) {
		t.Fatalf("Get after replacement = %+v, want empty", got)
	}
}

func TestScopedStoreLegacyAccountOnlyWhileRefreshMatches(t *testing.T) {
	acct := Credentials{AccessToken: "at-old", RefreshToken: "rt-old"}
	store := &accountTestStore{accounts: []Credentials{acct}}
	scoped := ScopedStore(store, acct)
	if got := scoped.Get(); got.AccessToken != "at-old" {
		t.Fatalf("Get = %+v, want captured account", got)
	}
	// Stored refresh token rotated by a re-login: the scope is stale.
	store.accounts = []Credentials{{AccessToken: "at-new", RefreshToken: "rt-new"}}
	if got := scoped.Get(); got != (Credentials{}) {
		t.Fatalf("Get after refresh-token change = %+v, want empty", got)
	}
}

// Legacy (identity-less) scoped matching: access-token-only accounts match by
// access token, replaced credentials match nothing, and an empty captured
// credential never matches a populated one.
func TestScopedStoreLegacyMatchingTable(t *testing.T) {
	cases := []struct {
		name     string
		captured Credentials
		stored   []Credentials
		want     string // want access token, "" means empty
	}{
		{
			name:     "access token only matches",
			captured: Credentials{AccessToken: "at-1"},
			stored:   []Credentials{{AccessToken: "at-1"}},
			want:     "at-1",
		},
		{
			name:     "access token replaced",
			captured: Credentials{AccessToken: "at-1"},
			stored:   []Credentials{{AccessToken: "at-2"}},
			want:     "",
		},
		{
			name:     "empty captured never matches populated",
			captured: Credentials{},
			stored:   []Credentials{{AccessToken: "at-9", RefreshToken: "rt-9"}},
			want:     "",
		},
		{
			name:     "empty refresh stored does not match populated refresh capture",
			captured: Credentials{AccessToken: "at-1", RefreshToken: "rt-1"},
			stored:   []Credentials{{AccessToken: "at-2"}},
			want:     "",
		},
		{
			name:     "refresh match wins over different access token",
			captured: Credentials{AccessToken: "at-1", RefreshToken: "rt-1"},
			stored:   []Credentials{{AccessToken: "at-2", RefreshToken: "rt-1"}},
			want:     "at-2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &accountTestStore{accounts: append([]Credentials(nil), tc.stored...)}
			scoped := ScopedStore(store, tc.captured)
			if got := scoped.Get().AccessToken; got != tc.want {
				t.Fatalf("Get access = %q, want %q", got, tc.want)
			}
		})
	}
}
