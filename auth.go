package main

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Credenziali della web UI: generate al primo avvio e salvate nel bucket locale "settings"
// (non replicato: ogni nodo ha le proprie). La password è salvata come hash PBKDF2.

const pbkdf2Iter = 200_000

func hashPassword(pass, saltHex string) string {
	salt, _ := hex.DecodeString(saltHex)
	k, _ := pbkdf2.Key(sha256.New, pass, salt, pbkdf2Iter, 32)
	return hex.EncodeToString(k)
}

// setUICredentials genera e salva una nuova coppia utente/password e la ritorna.
func (a *App) setUICredentials() (string, string, error) {
	user := "onoda-" + randomHex(3)
	pass := randomHex(12)
	salt := randomHex(16)
	err := a.db.PutSettings(map[string]string{
		"ui_user":      user,
		"ui_pass_salt": salt,
		"ui_pass_hash": hashPassword(pass, salt),
	})
	return user, pass, err
}

// ensureUI prepara credenziali e chiave di sessione se mancanti.
func (a *App) ensureUI() error {
	if a.db.Setting("ui_user") == "" {
		user, pass, err := a.setUICredentials()
		if err != nil {
			return err
		}
		// la password in chiaro non va nel log: solo in un file leggibile da root
		f := filepath.Join(a.dir, "ui-credentials.txt")
		if err := os.WriteFile(f, []byte(fmt.Sprintf("utente:   %s\npassword: %s\n", user, pass)), 0o600); err != nil {
			return err
		}
		a.log.Printf("credenziali web UI generate in %s (eliminare il file dopo averle annotate)", f)
	}
	key := a.db.Setting("session_key")
	if key == "" {
		key = randomHex(32)
		if err := a.db.PutSettings(map[string]string{"session_key": key}); err != nil {
			return err
		}
	}
	a.sessKey, _ = hex.DecodeString(key)
	return nil
}

func (a *App) checkUICredentials(user, pass string) bool {
	wantUser := a.db.Setting("ui_user")
	salt, hash := a.db.Setting("ui_pass_salt"), a.db.Setting("ui_pass_hash")
	if wantUser == "" || hash == "" {
		return false
	}
	okUser := subtle.ConstantTimeCompare([]byte(user), []byte(wantUser)) == 1
	okPass := subtle.ConstantTimeCompare([]byte(hashPassword(pass, salt)), []byte(hash)) == 1
	return okUser && okPass
}

var loginTpl = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html lang="it"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>onoda - login</title>
<style>body{margin:0;display:grid;place-items:center;min-height:100vh;font:14px system-ui,sans-serif;background:#0f1115;color:#e6e6e6}
form{background:#171a21;border:1px solid #262b36;border-radius:8px;padding:24px;display:grid;gap:10px;width:280px}
input{background:#0f1115;color:#e6e6e6;border:1px solid #262b36;border-radius:5px;padding:7px}
button{background:#4c8dff;color:#fff;border:0;border-radius:5px;padding:8px;cursor:pointer}.e{color:#e5484d}</style></head>
<body><form method="post" action="/login"><b>onoda</b>
{{if .}}<span class="e">{{.}}</span>{{end}}
<input name="user" placeholder="utente" autocomplete="username" required autofocus>
<input name="pass" type="password" placeholder="password" autocomplete="current-password" required>
<button>Accedi</button></form></body></html>`))

func (a *App) loginPage(w http.ResponseWriter, r *http.Request) {
	if a.opt().oauthEnabled() {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = loginTpl.Execute(w, "")
}

func (a *App) loginSubmit(w http.ResponseWriter, r *http.Request) {
	if a.opt().oauthEnabled() {
		http.Error(w, "login locale disabilitato (OAuth attivo)", http.StatusForbidden)
		return
	}
	user, pass := strings.TrimSpace(r.FormValue("user")), r.FormValue("pass")
	if !a.checkUICredentials(user, pass) {
		a.log.Printf("login UI fallito per %q da %s", user, r.RemoteAddr)
		time.Sleep(time.Second) // rallenta i tentativi
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = loginTpl.Execute(w, "credenziali non valide")
		return
	}
	a.setSession(w, user)
	http.Redirect(w, r, "/", http.StatusFound)
}

// resetUIPassword: usato dal flag -reset-ui-password.
func resetUIPassword(a *App) error {
	user, pass, err := a.setUICredentials()
	if err != nil {
		return err
	}
	fmt.Printf("nuove credenziali web UI:\n  utente:   %s\n  password: %s\n", user, pass)
	return nil
}
