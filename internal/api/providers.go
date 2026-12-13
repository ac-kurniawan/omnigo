package api

import (
	"fmt"
	"net/http"
	"sync"

	"github.com/ac-kurniawan/omnigo/internal/config"
	"github.com/ac-kurniawan/omnigo/internal/provider"
	_ "github.com/ac-kurniawan/omnigo/internal/provider/antigravity"
	_ "github.com/ac-kurniawan/omnigo/internal/provider/codebuddy"
	_ "github.com/ac-kurniawan/omnigo/internal/provider/codex"
	_ "github.com/ac-kurniawan/omnigo/internal/provider/commandcode"
	_ "github.com/ac-kurniawan/omnigo/internal/provider/opencode"
	"github.com/ac-kurniawan/omnigo/internal/vault"
)

type credStore struct {
	store *vault.Store
	name  string
}

func (s credStore) Get() provider.Credentials {
	accounts := s.Accounts()
	if len(accounts) == 0 {
		return provider.Credentials{}
	}
	return accounts[0]
}

func (s credStore) Accounts() []provider.Credentials {
	secrets := s.store.Get().Accounts(s.name)
	accounts := make([]provider.Credentials, 0, len(secrets))
	for _, secret := range secrets {
		accounts = append(accounts, credentialsFromSecret(secret))
	}
	return accounts
}

func (s credStore) Put(c provider.Credentials) error {
	identity := c.Identity()
	if identity == "" {
		current := s.Get()
		identity = current.Identity()
	}
	return s.PutAccount(identity, c)
}

func (s credStore) PutAccount(identity string, c provider.Credentials) error {
	return s.store.Update(func(v *vault.Vault) error {
		accounts := v.Accounts(s.name)
		for i := range accounts {
			if (identity != "" && accounts[i].Identity() == identity) || (identity == "" && i == 0) {
				accounts[i] = secretFromCredentials(c)
				if v.ProviderAccounts == nil {
					v.ProviderAccounts = make(map[string][]vault.ProviderSecret)
				}
				v.ProviderAccounts[s.name] = accounts
				delete(v.ProviderSecrets, s.name)
				return nil
			}
		}
		// An identified refresh must never append an account: if the identity
		// is gone, the credential was deleted or replaced and the write is a
		// resurrection. The empty-identity path keeps the upsert for a first
		// login.
		if identity != "" {
			return fmt.Errorf("account not found")
		}
		v.UpsertAccount(s.name, secretFromCredentials(c))
		return nil
	})
}

func credentialsFromSecret(sec vault.ProviderSecret) provider.Credentials {
	return provider.Credentials{
		APIKey: sec.APIKey, AccessToken: sec.AccessToken, RefreshToken: sec.RefreshToken,
		IDToken: sec.IDToken, ExpiresAt: sec.ExpiresAt, ProjectID: sec.ProjectID,
		AccountID: sec.AccountID, UserID: sec.UserID, Email: sec.Email,
	}
}

func secretFromCredentials(c provider.Credentials) vault.ProviderSecret {
	return vault.ProviderSecret{
		APIKey: c.APIKey, AccessToken: c.AccessToken, RefreshToken: c.RefreshToken,
		IDToken: c.IDToken, ExpiresAt: c.ExpiresAt, ProjectID: c.ProjectID,
		AccountID: c.AccountID, UserID: c.UserID, Email: c.Email,
	}
}

// buildProvider returns the serving provider (possibly concurrency-limited)
// and the unwrapped concrete provider, which keeps its quota/observer/drain
// interfaces reachable behind a limit.
func buildProvider(cfg config.Provider, store *vault.Store, transport http.RoundTripper, defaults config.Timeouts, managers *sync.Map) (provider.Provider, provider.Provider, error) {
	factory, ok := provider.Get(cfg.Type)
	if !ok {
		return nil, nil, fmt.Errorf("unknown provider type %q", cfg.Type)
	}
	unwrapped := factory(provider.Config{
		Name:          cfg.Name,
		BaseURL:       cfg.BaseURL,
		Models:        cfg.Models,
		Timeout:       cfg.ParsedTimeout(defaults.Request),
		StreamTimeout: cfg.ParsedStreamTimeout(defaults.Stream),
		Transport:     transport,
		TokenManagers: managers,
		Quota: provider.QuotaConfig{
			MonthlyCredits: cfg.Quota.MonthlyCredits,
			FiveHourCap:    cfg.Quota.FiveHourCap,
			WeeklyCap:      cfg.Quota.WeeklyCap,
		},
	}, credStore{store: store, name: cfg.Name})
	p := unwrapped
	if cfg.MaxConcurrency > 0 {
		p = provider.WithConcurrencyLimit(p, cfg.MaxConcurrency)
	}
	return p, unwrapped, nil
}
