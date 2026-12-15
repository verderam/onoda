package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// Config: parametri locali del nodo (onoda.json). I parametri di cluster stanno
// invece nella tabella options del db e vengono replicati (vedi options.go).

type OAuthConfig struct {
	ClientID      string   `json:"client_id"`
	ClientSecret  string   `json:"client_secret"`
	RedirectURL   string   `json:"redirect_url"`   // default: http://localhost:<porta ui>/auth/callback
	AllowedDomain string   `json:"allowed_domain"` // dominio Google Workspace ammesso
	AllowedEmails []string `json:"allowed_emails"` // in alternativa/aggiunta al dominio
}

type Config struct {
	APIListen     string      `json:"api_listen"`      // API tra peer (pubblica)
	UIListen      string      `json:"ui_listen"`       // web UI (solo interna)
	PublicURL     string      `json:"public_url"`      // URL API con cui gli altri peer raggiungono questo nodo
	ClusterToken  string      `json:"cluster_token"`   // segreto condiviso, identico su tutti i nodi
	TLSCert       string      `json:"tls_cert"`        // TLS per le API tra peer
	TLSKey        string      `json:"tls_key"`         //
	TLSSkipVerify bool        `json:"tls_skip_verify"` // solo per certificati self-signed tra peer
	OAuth         OAuthConfig `json:"oauth"`           // opzionale, sostituisce il login locale
}

func defaultConfig() *Config {
	return &Config{APIListen: ":65045", UIListen: "127.0.0.1:65046"}
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func writeConfig(path string, cfg *Config) error {
	out, _ := json.MarshalIndent(cfg, "", "  ")
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

// loadConfig legge la configurazione; se manca la crea con i valori di default.
func loadConfig(path string) (*Config, bool, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		cfg.ClusterToken = randomHex(32)
		return cfg, true, writeConfig(path, cfg)
	}
	if err != nil {
		return nil, false, err
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	if len(cfg.ClusterToken) < 16 {
		return nil, false, errors.New("cluster_token mancante o troppo corto (min 16 caratteri)")
	}
	return cfg, false, nil
}

func (c *Config) oauthEnabled() bool { return c.OAuth.ClientID != "" && c.OAuth.ClientSecret != "" }
