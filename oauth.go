package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// OAuth2 / OpenID Connect con Google implementato con la sola libreria standard.

const (
	googleAuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	googleTokenURL    = "https://oauth2.googleapis.com/token"
	googleUserinfoURL = "https://openidconnect.googleapis.com/v1/userinfo"
	sessionTTL        = 12 * time.Hour
)

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
func unb64(s string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return string(b), err
}

func (a *App) redirectURL() string {
	if a.cfg.OAuth.RedirectURL != "" {
		return a.cfg.OAuth.RedirectURL
	}
	return a.self().URL + "/auth/callback"
}

func (a *App) secureCookies() bool { return a.cfg.TLSCert != "" }

func (a *App) authLogin(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.oauthEnabled() {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	state := randomHex(16)
	http.SetCookie(w, &http.Cookie{Name: "onoda_state", Value: state, Path: "/auth", MaxAge: 600, HttpOnly: true, Secure: a.secureCookies(), SameSite: http.SameSiteLaxMode})
	q := url.Values{
		"client_id":     {a.cfg.OAuth.ClientID},
		"redirect_uri":  {a.redirectURL()},
		"response_type": {"code"},
		"scope":         {"openid email"},
		"state":         {state},
		"prompt":        {"select_account"},
	}
	if a.cfg.OAuth.AllowedDomain != "" {
		q.Set("hd", a.cfg.OAuth.AllowedDomain)
	}
	http.Redirect(w, r, googleAuthURL+"?"+q.Encode(), http.StatusFound)
}

func (a *App) authCallback(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("onoda_state")
	if err != nil || c.Value == "" || c.Value != r.URL.Query().Get("state") {
		http.Error(w, "state non valido", http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, "codice mancante", http.StatusBadRequest)
		return
	}
	email, err := a.exchangeCode(code)
	if err != nil {
		a.log.Printf("login fallito: %v", err)
		http.Error(w, "login fallito", http.StatusForbidden)
		return
	}
	a.log.Printf("login UI: %s", email)
	exp := time.Now().Add(sessionTTL).UnixMilli()
	http.SetCookie(w, &http.Cookie{Name: "onoda_session", Value: a.signSession(email, exp), Path: "/", MaxAge: int(sessionTTL.Seconds()), HttpOnly: true, Secure: a.secureCookies(), SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (a *App) exchangeCode(code string) (string, error) {
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.PostForm(googleTokenURL, url.Values{
		"code":          {code},
		"client_id":     {a.cfg.OAuth.ClientID},
		"client_secret": {a.cfg.OAuth.ClientSecret},
		"redirect_uri":  {a.redirectURL()},
		"grant_type":    {"authorization_code"},
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("token: %v %s", err, tok.Error)
	}

	req, _ := http.NewRequest("GET", googleUserinfoURL, nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	resp2, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp2.Body.Close()
	var ui struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		HD            string `json:"hd"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&ui); err != nil {
		return "", err
	}
	if ui.Email == "" || !ui.EmailVerified {
		return "", fmt.Errorf("email non verificata")
	}
	o := a.cfg.OAuth
	allowed := slices.ContainsFunc(o.AllowedEmails, func(e string) bool { return strings.EqualFold(e, ui.Email) }) ||
		(o.AllowedDomain != "" && strings.EqualFold(ui.HD, o.AllowedDomain))
	if !allowed {
		return "", fmt.Errorf("%s non autorizzato", ui.Email)
	}
	return ui.Email, nil
}

func (a *App) authLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "onoda_session", Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/", http.StatusFound)
}
