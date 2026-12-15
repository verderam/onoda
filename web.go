package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

// serveAPI: API tra peer (porta pubblica, default :65045), autenticate con cluster_token.
func (a *App) serveAPI() error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]string{"peers_id": a.selfID}) })
	mux.HandleFunc("GET /api/v1/status", a.peerAuth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.localStatus()) }))
	mux.HandleFunc("GET /api/v1/dump", a.peerAuth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.db.Dump()) }))
	mux.HandleFunc("POST /api/v1/sync", a.peerAuth(a.apiSync))

	o := a.opt()
	srv := &http.Server{Addr: o.APIListen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	a.log.Printf("API peer in ascolto su %s", o.APIListen)
	if o.TLSCert != "" {
		return srv.ListenAndServeTLS(o.TLSCert, o.TLSKey)
	}
	a.log.Printf("ATTENZIONE: TLS non configurato sulle API, token e credenziali Robot viaggiano in chiaro")
	return srv.ListenAndServe()
}

// serveUI: web UI (default 127.0.0.1:65046, solo interna).
func (a *App) serveUI() error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.uiAuth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	}))
	mux.HandleFunc("GET /ws", a.uiAuth(a.hub.serveWS))
	mux.HandleFunc("GET /ui/api/state", a.uiAuth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.uiState()) }))
	mux.HandleFunc("POST /ui/api/monitors", a.uiAuth(a.uiPutMonitor))
	mux.HandleFunc("DELETE /ui/api/monitors/{id}", a.uiAuth(a.uiDeleteMonitor))
	mux.HandleFunc("POST /ui/api/monitors/{id}/failback", a.uiAuth(a.uiFailback))
	mux.HandleFunc("GET /ui/api/token", a.uiAuth(a.uiGetToken))
	mux.HandleFunc("POST /ui/api/options", a.uiAuth(a.uiPutOptions))
	mux.HandleFunc("POST /ui/api/sync", a.uiAuth(a.uiSync))
	mux.HandleFunc("POST /ui/api/alert/test", a.uiAuth(a.uiTestAlert))
	mux.HandleFunc("POST /ui/api/peers", a.uiAuth(a.uiPutPeer))
	mux.HandleFunc("DELETE /ui/api/peers/{id}", a.uiAuth(a.uiDeletePeer))
	mux.HandleFunc("POST /ui/api/join", a.uiAuth(a.uiJoin))

	// login locale (default) oppure OAuth2 Google Workspace se configurato
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.loginSubmit)
	mux.HandleFunc("GET /logout", a.logout)
	mux.HandleFunc("GET /auth/login", a.authLogin)
	mux.HandleFunc("GET /auth/callback", a.authCallback)

	srv := &http.Server{Addr: a.opt().UIListen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	a.log.Printf("web UI in ascolto su %s", a.opt().UIListen)
	return srv.ListenAndServe()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// --- API peer ---------------------------------------------------------------

func (a *App) peerAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		want := []byte("Bearer " + a.opt().ClusterToken) // letto a ogni richiesta: può cambiare
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			httpError(w, http.StatusUnauthorized, "token non valido")
			return
		}
		h(w, r)
	}
}

func (a *App) apiSync(w http.ResponseWriter, r *http.Request) {
	var d Dump
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&d); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.mergeRemote(d); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// --- sessione UI ---------------------------------------------------------------
// Cookie firmato (HMAC) con una chiave casuale locale salvata nel db.

func (a *App) signSession(user string, exp int64) string {
	payload := user + "|" + time.UnixMilli(exp).UTC().Format(time.RFC3339)
	mac := hmac.New(sha256.New, a.sessKey)
	mac.Write([]byte(payload))
	return b64(payload) + "." + b64(string(mac.Sum(nil)))
}

func (a *App) sessionUser(r *http.Request) string {
	c, err := r.Cookie("onoda_session")
	if err != nil {
		return ""
	}
	p, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return ""
	}
	payload, err1 := unb64(p)
	gotSig, err2 := unb64(sig)
	if err1 != nil || err2 != nil {
		return ""
	}
	mac := hmac.New(sha256.New, a.sessKey)
	mac.Write([]byte(payload))
	if !hmac.Equal(mac.Sum(nil), []byte(gotSig)) {
		return ""
	}
	user, expS, _ := strings.Cut(payload, "|")
	exp, err := time.Parse(time.RFC3339, expS)
	if err != nil || time.Now().After(exp) {
		return ""
	}
	return user
}

func (a *App) setSession(w http.ResponseWriter, user string) {
	exp := time.Now().Add(sessionTTL).UnixMilli()
	http.SetCookie(w, &http.Cookie{Name: "onoda_session", Value: a.signSession(user, exp), Path: "/",
		MaxAge: int(sessionTTL.Seconds()), HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func (a *App) uiAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.sessionUser(r) == "" {
			if strings.HasPrefix(r.URL.Path, "/ui/api/") || r.URL.Path == "/ws" {
				httpError(w, http.StatusUnauthorized, "login richiesto")
			} else if a.opt().oauthEnabled() {
				http.Redirect(w, r, "/auth/login", http.StatusFound)
			} else {
				http.Redirect(w, r, "/login", http.StatusFound)
			}
			return
		}
		h(w, r)
	}
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "onoda_session", Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusFound)
}
