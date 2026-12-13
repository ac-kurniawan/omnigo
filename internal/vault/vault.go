package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ac-kurniawan/omnigo/internal/config"
)

type ProviderSecret struct {
	APIKey       string    `yaml:"api_key,omitempty"`
	AccessToken  string    `yaml:"access_token,omitempty"`
	RefreshToken string    `yaml:"refresh_token,omitempty"`
	IDToken      string    `yaml:"id_token,omitempty"`
	ExpiresAt    time.Time `yaml:"expires_at,omitempty"`
	ProjectID    string    `yaml:"project_id,omitempty"`
	AccountID    string    `yaml:"account_id,omitempty"`
	UserID       string    `yaml:"user_id,omitempty"`
	Email        string    `yaml:"email,omitempty"`
}

type ClientKey struct {
	ID        string    `yaml:"id"`
	Name      string    `yaml:"name"`
	KeyHash   string    `yaml:"key_hash"`
	Prefix    string    `yaml:"prefix"`
	CreatedAt time.Time `yaml:"created_at"`
	Active    bool      `yaml:"active"`
}

type Vault struct {
	ProviderSecrets  map[string]ProviderSecret   `yaml:"provider_secrets,omitempty"`
	ProviderAccounts map[string][]ProviderSecret `yaml:"provider_accounts,omitempty"`
	ClientKeys       []ClientKey                 `yaml:"client_keys"`
	// Langfuse holds the project public/secret key for OTLP export.
	Langfuse LangfuseSecret `yaml:"langfuse,omitempty"`
}

// LangfuseSecret is the Langfuse project key pair used for OTLP export.
type LangfuseSecret struct {
	PublicKey string `yaml:"public_key,omitempty"`
	SecretKey string `yaml:"secret_key,omitempty"`
}

func (s LangfuseSecret) Empty() bool { return s.PublicKey == "" && s.SecretKey == "" }

func (v *Vault) Accounts(name string) []ProviderSecret {
	if accounts := v.ProviderAccounts[name]; len(accounts) > 0 {
		return accounts
	}
	if secret, ok := v.ProviderSecrets[name]; ok && !secret.Empty() {
		return []ProviderSecret{secret}
	}
	return nil
}
func (s ProviderSecret) Identity() string {
	if s.UserID != "" && s.AccountID != "" && s.UserID != s.AccountID {
		return s.AccountID + ":" + s.UserID
	}
	if s.UserID != "" {
		return s.UserID
	}
	if s.AccountID != "" && s.Email != "" && s.AccountID != s.Email {
		return s.AccountID + ":" + s.Email
	}
	if s.AccountID != "" {
		return s.AccountID
	}
	if s.Email != "" {
		return s.Email
	}
	if s.APIKey != "" {
		return "api-key"
	}
	return ""
}

func (s ProviderSecret) Empty() bool {
	return s.APIKey == "" && s.AccessToken == "" && s.RefreshToken == "" && s.IDToken == "" && s.ProjectID == "" && s.AccountID == "" && s.UserID == "" && s.Email == ""
}

func (v *Vault) UpsertAccount(name string, secret ProviderSecret) {
	if v.ProviderAccounts == nil {
		v.ProviderAccounts = make(map[string][]ProviderSecret)
	}
	accounts := v.Accounts(name)
	identity := secret.Identity()
	for i := range accounts {
		if identity != "" && accounts[i].Identity() == identity {
			accounts[i] = secret
			v.ProviderAccounts[name] = accounts
			delete(v.ProviderSecrets, name)
			return
		}
		if secret.AccountID != "" && accounts[i].AccountID == secret.AccountID &&
			accounts[i].UserID == "" && (accounts[i].Email == "" || accounts[i].Email == secret.Email) {
			accounts[i] = secret
			v.ProviderAccounts[name] = accounts
			delete(v.ProviderSecrets, name)
			return
		}
	}
	v.ProviderAccounts[name] = append(accounts, secret)
	delete(v.ProviderSecrets, name)
}

type file struct {
	Version    int    `yaml:"version"`
	Nonce      []byte `yaml:"nonce"`
	Ciphertext []byte `yaml:"ciphertext"`
}

func encrypt(key, plaintext []byte) (nonce, ciphertext []byte, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	return nonce, gcm.Seal(nil, nonce, plaintext, nil), nil
}

func decrypt(key, nonce, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ciphertext, nil)
}

func Save(path string, key []byte, v *Vault) error {
	plaintext, err := yaml.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal vault: %w", err)
	}
	nonce, ciphertext, err := encrypt(key, plaintext)
	if err != nil {
		return fmt.Errorf("encrypt vault: %w", err)
	}
	out, err := yaml.Marshal(file{Version: 1, Nonce: nonce, Ciphertext: ciphertext})
	if err != nil {
		return fmt.Errorf("marshal file: %w", err)
	}
	if err := config.WriteFileAtomic(path, out, 0o600); err != nil {
		return fmt.Errorf("write vault: %w", err)
	}
	return nil
}

func Load(path string, key []byte) (*Vault, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read vault: %w", err)
	}
	var f file
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse vault: %w", err)
	}
	plaintext, err := decrypt(key, f.Nonce, f.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("decrypt vault: %w", err)
	}
	var v Vault
	if err := yaml.Unmarshal(plaintext, &v); err != nil {
		return nil, fmt.Errorf("unmarshal vault: %w", err)
	}
	if v.ProviderSecrets == nil {
		v.ProviderSecrets = make(map[string]ProviderSecret)
	}
	if v.ProviderAccounts == nil {
		v.ProviderAccounts = make(map[string][]ProviderSecret)
	}
	legacy := len(v.ProviderSecrets) > 0
	for name, secret := range v.ProviderSecrets {
		if !secret.Empty() && len(v.ProviderAccounts[name]) == 0 {
			v.ProviderAccounts[name] = []ProviderSecret{secret}
		}
	}
	if legacy {
		v.ProviderSecrets = make(map[string]ProviderSecret)
		if err := Save(path, key, &v); err != nil {
			return nil, fmt.Errorf("migrate vault: %w", err)
		}
	}
	return &v, nil
}

func ResolveKey(envKey, keyPath string) ([]byte, error) {
	if envKey == "" {
		envKey = os.Getenv("OMNIGO_SECRET_KEY")
		if envKey == "" {
			envKey = os.Getenv("AIGO_SECRET_KEY")
		}
	}
	if envKey != "" {
		if len(envKey) != 32 {
			return nil, fmt.Errorf("OMNIGO_SECRET_KEY must be exactly 32 bytes")
		}
		return []byte(envKey), nil
	}
	b, err := os.ReadFile(keyPath)
	if err == nil {
		if len(b) != 32 {
			return nil, fmt.Errorf("key file %s must be exactly 32 bytes", keyPath)
		}
		return b, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := config.WriteFileAtomic(keyPath, key, 0o600); err != nil {
		return nil, fmt.Errorf("write key file: %w", err)
	}
	return key, nil
}
