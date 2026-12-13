package dashboard

import (
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/ac-kurniawan/omnigo/internal/config"
	"github.com/ac-kurniawan/omnigo/internal/vault"
)

func (s *Server) createProvider(w http.ResponseWriter, r *http.Request) {
	name := r.FormValue("name")
	typ := r.FormValue("type")
	baseURL := r.FormValue("base_url")
	apiKey := r.FormValue("api_key")

	if name == "" || typ == "" {
		http.Error(w, "name and type are required", http.StatusBadRequest)
		return
	}

	newP := config.Provider{
		Name:    name,
		Type:    typ,
		BaseURL: baseURL,
	}

	if s.mutate != nil {
		err := s.mutate(func(c *config.Config) error {
			for _, p := range c.Providers {
				if p.Name == name {
					return fmt.Errorf("provider %q already exists", name)
				}
			}
			c.Providers = append(c.Providers, newP)
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if apiKey != "" {
		if err := s.store.Update(func(v *vault.Vault) error {
			accounts := v.Accounts(name)
			if len(accounts) == 0 {
				v.UpsertAccount(name, vault.ProviderSecret{APIKey: apiKey})
			} else {
				accounts[0].APIKey = apiKey
				if v.ProviderAccounts == nil {
					v.ProviderAccounts = make(map[string][]vault.ProviderSecret)
				}
				v.ProviderAccounts[name] = accounts
				delete(v.ProviderSecrets, name)
			}
			return nil
		}); err != nil {
			http.Error(w, "failed to save provider key", http.StatusInternalServerError)
			return
		}
	}

	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderProviders(w)
}

func (s *Server) setProviderKey(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	singleKey := strings.TrimSpace(r.FormValue("api_key"))
	bulkKeys := strings.TrimSpace(r.FormValue("bulk_keys"))
	appendMode := r.FormValue("append") == "true" || r.FormValue("append") == "1"

	if err := s.store.Update(func(v *vault.Vault) error {
		if v.ProviderAccounts == nil {
			v.ProviderAccounts = make(map[string][]vault.ProviderSecret)
		}

		if bulkKeys != "" {
			var newAccounts []vault.ProviderSecret
			if appendMode {
				newAccounts = append(newAccounts, v.Accounts(name)...)
			}

			lines := strings.Split(bulkKeys, "\n")
			idx := 1
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				parts := strings.SplitN(line, "|", 2)
				var accID, key string
				if len(parts) == 2 {
					accID = strings.TrimSpace(parts[0])
					key = strings.TrimSpace(parts[1])
				} else {
					accID = fmt.Sprintf("key-%d", len(newAccounts)+1)
					key = strings.TrimSpace(parts[0])
				}
				if key != "" {
					newAccounts = append(newAccounts, vault.ProviderSecret{
						AccountID: accID,
						APIKey:    key,
					})
					idx++
				}
			}

			if len(newAccounts) > 0 {
				v.ProviderAccounts[name] = newAccounts
				delete(v.ProviderSecrets, name)
				return nil
			}
		}

		// Single key fallback / update
		accounts := v.Accounts(name)
		if len(accounts) == 0 {
			v.UpsertAccount(name, vault.ProviderSecret{APIKey: singleKey})
		} else {
			accounts[0].APIKey = singleKey
			v.ProviderAccounts[name] = accounts
			delete(v.ProviderSecrets, name)
		}
		return nil
	}); err != nil {
		http.Error(w, "failed to save provider key", http.StatusInternalServerError)
		return
	}

	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderProviders(w)
}

func (s *Server) deleteProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	if s.mutate != nil {
		err := s.mutate(func(c *config.Config) error {
			var kept []config.Provider
			for _, p := range c.Providers {
				if p.Name != name {
					kept = append(kept, p)
				}
			}
			c.Providers = kept
			config.PruneComboTargets(c)
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	if err := s.store.Update(func(v *vault.Vault) error {
		delete(v.ProviderSecrets, name)
		delete(v.ProviderAccounts, name)
		return nil
	}); err != nil {
		http.Error(w, "failed to remove provider credentials", http.StatusInternalServerError)
		return
	}

	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderProviders(w)
}

func (s *Server) deleteProviderAccount(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	identity := r.PathValue("identity")
	if s.findProvider(name) == nil || identity == "" {
		http.NotFound(w, r)
		return
	}
	if err := s.store.Update(func(v *vault.Vault) error {
		accounts := v.Accounts(name)
		kept := make([]vault.ProviderSecret, 0, len(accounts))
		for _, account := range accounts {
			if account.Identity() != identity {
				kept = append(kept, account)
			}
		}
		if len(kept) == len(accounts) {
			return fmt.Errorf("account not found")
		}
		if v.ProviderAccounts == nil {
			v.ProviderAccounts = make(map[string][]vault.ProviderSecret)
		}
		v.ProviderAccounts[name] = kept
		delete(v.ProviderSecrets, name)
		return nil
	}); err != nil {
		http.Error(w, "failed to remove account", http.StatusBadRequest)
		return
	}
	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderProviders(w)
}

func (s *Server) toggleProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	if s.mutate != nil {
		err := s.mutate(func(c *config.Config) error {
			for _, p := range c.Providers {
				if p.Name == name {
					return config.SetProviderDisabled(c, name, !p.Disabled)
				}
			}
			return fmt.Errorf("provider %q not found", name)
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderProviders(w)
}

// updateProviderTimeouts replaces one provider's request and stream timeout
// overrides. Empty values clear the override so the provider inherits the
// server default. An invalid duration is rejected and the previous values are
// restored, matching the combo edit path.
func (s *Server) updateProviderTimeouts(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	timeout := strings.TrimSpace(r.FormValue("timeout"))
	streamTimeout := strings.TrimSpace(r.FormValue("stream_timeout"))

	if s.mutate != nil {
		err := s.mutate(func(c *config.Config) error {
			var prev config.Provider
			found := false
			for _, p := range c.Providers {
				if p.Name == name {
					prev = p
					found = true
					break
				}
			}
			if err := config.SetProviderTimeouts(c, name, timeout, streamTimeout); err != nil {
				return err
			}
			if err := c.Validate(); err != nil {
				if found {
					for i := range c.Providers {
						if c.Providers[i].Name == name {
							c.Providers[i] = prev
							break
						}
					}
				}
				return err
			}
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderProviders(w)
}

// updateServerTimeouts replaces the server-wide request and stream timeout
// defaults. Empty values restore the built-in defaults (60s and 15m). "0" for
// the stream timeout is accepted and means unbounded.
func (s *Server) updateServerTimeouts(w http.ResponseWriter, r *http.Request) {
	timeout := strings.TrimSpace(r.FormValue("timeout"))
	streamTimeout := strings.TrimSpace(r.FormValue("stream_timeout"))

	if s.mutate != nil {
		err := s.mutate(func(c *config.Config) error {
			prev := c.Server
			if err := config.SetServerTimeouts(c, timeout, streamTimeout); err != nil {
				return err
			}
			if err := c.Validate(); err != nil {
				c.Server = prev
				return err
			}
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderSettings(w)
}

// updateLangfuse replaces the Langfuse tracing settings. The key pair is
// written to the encrypted vault; leaving both key fields blank keeps the
// stored pair, and "********" in the secret field means unchanged.
func (s *Server) updateLangfuse(w http.ResponseWriter, r *http.Request) {
	enabled := r.FormValue("enabled") == "on"
	capture := r.FormValue("capture_content") == "on"
	host := strings.TrimSpace(r.FormValue("host"))
	publicKey := strings.TrimSpace(r.FormValue("public_key"))
	secretKey := strings.TrimSpace(r.FormValue("secret_key"))

	if (publicKey == "") != (secretKey == "") {
		http.Error(w, "public key and secret key must be set together", http.StatusBadRequest)
		return
	}
	if secretKey == "********" {
		secretKey = ""
		publicKey = ""
	}

	if s.mutate != nil {
		err := s.mutate(func(c *config.Config) error {
			prev := c.Observability.Langfuse
			c.Observability.Langfuse = config.Langfuse{
				Enabled:        &enabled,
				Host:           host,
				CaptureContent: &capture,
			}
			if err := c.Validate(); err != nil {
				c.Observability.Langfuse = prev
				return err
			}
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if publicKey != "" && s.store != nil {
		sec := vault.LangfuseSecret{PublicKey: publicKey, SecretKey: secretKey}
		if err := s.store.Update(func(v *vault.Vault) error {
			v.Langfuse = sec
			return nil
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderSettings(w)
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w)
}

func (s *Server) renderSettings(w http.ResponseWriter) {
	data := viewData{
		Server:       s.getCfg().Server,
		Langfuse:     s.getCfg().Observability.Langfuse,
		LangfuseKeys: s.store.Get().Langfuse,
	}
	if err := s.tmpl.ExecuteTemplate(w, "settings", data); err != nil {
		log.Printf("dashboard: render settings: %v", err)
	}
}

func (s *Server) getProviders(w http.ResponseWriter, r *http.Request) {
	s.renderProviders(w)
}

func (s *Server) renderProviders(w http.ResponseWriter) {
	snapshot := s.store.Get()
	data := viewData{
		Providers: s.getCfg().Providers,
		Secrets:   snapshot.ProviderSecrets,
		Accounts:  snapshot.ProviderAccounts,
		Tracker:   s.tracker,
		Quota:     s.quotaCache,
	}
	if err := s.tmpl.ExecuteTemplate(w, "providers", data); err != nil {
		// A template error after headers are sent cannot change the status, so
		// log it: silently truncating the page hides the failure from the
		// operator entirely.
		log.Printf("dashboard: render providers: %v", err)
	}
}
