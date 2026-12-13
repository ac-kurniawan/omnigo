package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ac-kurniawan/omnigo/internal/provider"
)

type TokenManager struct {
	store            provider.CredStore
	mu               sync.Mutex
	deadAccessToken  string
	deadRefreshToken string
	// pending is a rotated credential whose persistence failed. It is retried
	// from memory on the next call so the superseded refresh token is never
	// spent twice upstream. prevAccess/prevRefresh are the pair it rotated
	// from: while the store still holds either pair, the rotation is ours to
	// persist; once the store moves to a third pair (a fresh login), the
	// pending rotation is discarded instead of clobbering it.
	pending     *provider.Credentials
	prevAccess  string
	prevRefresh string
}

func NewTokenManager(store provider.CredStore) *TokenManager {
	return &TokenManager{store: store}
}

func (m *TokenManager) EnsureFreshToken(ctx context.Context) (provider.Credentials, error) {
	creds := m.store.Get()
	if creds.AccessToken == "" && creds.RefreshToken == "" {
		return creds, fmt.Errorf("codex: not authenticated")
	}
	if m.credentialsDead(creds) {
		return creds, reauthenticationError()
	}
	if tokenFresh(creds) {
		return creds, nil
	}
	return m.refresh(ctx, "", false)
}

func (m *TokenManager) ForceRefreshToken(ctx context.Context, previousAccessToken string) (provider.Credentials, error) {
	return m.refresh(ctx, previousAccessToken, true)
}

func (m *TokenManager) refresh(ctx context.Context, previousAccessToken string, forced bool) (provider.Credentials, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.pending != nil {
		creds := m.store.Get()
		samePair := creds.AccessToken == m.pending.AccessToken && creds.RefreshToken == m.pending.RefreshToken
		prevPair := creds.AccessToken == m.prevAccess && creds.RefreshToken == m.prevRefresh && m.prevRefresh != ""
		if samePair || prevPair {
			pending := *m.pending
			if err := m.store.Put(pending); err != nil {
				return pending, fmt.Errorf("persist refreshed Codex credentials: %w", err)
			}
			m.pending = nil
			return pending, nil
		}
		// The store holds a third pair (a fresh login) or nothing: discard
		// the pending rotation and fall through with what the store has now.
		m.pending = nil
	}

	creds := m.store.Get()
	if forced {
		if previousAccessToken != "" && creds.AccessToken != previousAccessToken {
			return creds, nil
		}
	} else if tokenFresh(creds) {
		return creds, nil
	}
	if creds.RefreshToken == "" {
		return creds, fmt.Errorf("codex: no refresh token")
	}
	if creds.AccessToken == m.deadAccessToken && creds.RefreshToken == m.deadRefreshToken {
		return creds, reauthenticationError()
	}
	m.deadAccessToken = ""
	m.deadRefreshToken = ""

	tok, err := Refresh(ctx, creds.RefreshToken)
	if err != nil {
		if isUnrecoverableRefreshError(err) {
			m.deadAccessToken = creds.AccessToken
			m.deadRefreshToken = creds.RefreshToken
			return creds, reauthenticationError()
		}
		return creds, err
	}
	prevAccess, prevRefresh := creds.AccessToken, creds.RefreshToken
	creds.AccessToken = tok.AccessToken
	creds.ExpiresAt = tok.ExpiresAt
	if tok.RefreshToken != "" {
		creds.RefreshToken = tok.RefreshToken
	}
	if tok.IDToken != "" {
		if claims, err := ParseIDTokenClaims(tok.IDToken); err == nil {
			creds.IDToken = tok.IDToken
			creds.Email = claims.Email
			creds.AccountID = claims.AccountID
			creds.UserID = claims.UserID
		}
	}
	if err := m.store.Put(creds); err != nil {
		rotated := creds
		m.pending = &rotated
		m.prevAccess, m.prevRefresh = prevAccess, prevRefresh
		return creds, fmt.Errorf("persist refreshed Codex credentials: %w", err)
	}
	return creds, nil
}

func (m *TokenManager) credentialsDead(creds provider.Credentials) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return creds.AccessToken == m.deadAccessToken && creds.RefreshToken == m.deadRefreshToken
}

func reauthenticationError() error {
	return fmt.Errorf("codex: re-authentication required; use Connect ChatGPT")
}

func tokenFresh(creds provider.Credentials) bool {
	return creds.AccessToken != "" && !creds.ExpiresAt.IsZero() && time.Until(creds.ExpiresAt) > 5*time.Minute
}

func Refresh(ctx context.Context, refreshToken string) (*Token, error) {
	body, err := json.Marshal(map[string]string{
		"client_id":     ClientID,
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
	})
	if err != nil {
		return nil, fmt.Errorf("encode refresh request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	return exchange(req)
}
