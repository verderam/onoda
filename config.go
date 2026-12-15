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

type OAuthConfig struct {
	ClientID      string   `json:"client_id"`
	ClientSecret  string   `json:"client_secret"`
	RedirectURL   string   `json:"redirect_url"`   // default: http://localhost:<porta ui>/auth/callback
	AllowedDomain string   `json:"allowed_domain"` // dominio Google Workspace ammesso
	AllowedEmails []string `json:"allowed_emails"` // in alternativa/aggiunta al dominio
}

type Config struct {
	APIListen     string `json:"api_listen"`    // API tra peer (pubblica)
	UIListen      string `json:"ui_listen"`     // web UI (solo interna)
	PublicURL     string `json:"public_url"`    // URL API con cui gli altri peer raggiungono questo nodo
	ClusterToken  string `json:"cluster_token"` // segreto condiviso, identico su tutti i nodi
	TLSCert       string `json:"tls_cert"`
	TLSKey        string `json:"tls_key"`
	TLSSkipVerify bool   `json:"tls_skip_verify"` // solo per certificati self-signed tra peer

	CheckIntervalS  int      `json:"check_interval_s"`
	TimeoutS        int      `json:"timeout_s"`
	DownAfterS      int      `json:"down_after_s"`      // down continuativo prima di dichiarare il disservizio
	RetryAfterS     int      `json:"retry_after_s"`     // attesa prima di ritentare un'azione fallita
	RemindIntervalS int      `json:"remind_interval_s"` // intervallo dello script di remind
	SyncIntervalS   int      `json:"sync_interval_s"`   // anti-entropy: pull periodico del db dai peer
	RetentionDays   int      `json:"retention_days"`    // pulizia di downs/events
	WebProbes       []string `json:"web_probes"`        // verifica della rete locale
	RobotURL        string   `json:"robot_url"`

	OAuth OAuthConfig `json:"oauth"`
}

func defaultConfig() *Config {
	return &Config{
		APIListen:       ":65045",
		UIListen:        "127.0.0.1:65046",
		CheckIntervalS:  10,
		TimeoutS:        5,
		DownAfterS:      60,
		RetryAfterS:     900,
		RemindIntervalS: 3600,
		SyncIntervalS:   60,
		RetentionDays:   30,
		WebProbes:       []string{"https://www.google.com", "https://www.cloudflare.com", "https://www.microsoft.com"},
		RobotURL:        "https://robot-ws.your-server.de",
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// loadConfig legge la configurazione; se manca la crea con i valori di default.
func loadConfig(path string) (*Config, bool, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		cfg.ClusterToken = randomHex(32)
		out, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
			return nil, false, err
		}
		return cfg, true, nil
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
