package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

func (a *App) serve() error {
	mux := http.NewServeMux()

	// API tra peer (Bearer cluster_token)
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]string{"peers_id": a.selfID}) })
	mux.HandleFunc("GET /api/v1/status", a.peerAuth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.localStatus()) }))
	mux.HandleFunc("GET /api/v1/dump", a.peerAuth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.db.Dump()) }))
	mux.HandleFunc("POST /api/v1/sync", a.peerAuth(a.apiSync))

	// Web UI
	mux.HandleFunc("GET /{$}", a.uiAuth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	}))
	mux.HandleFunc("GET /ws", a.uiAuth(a.hub.serveWS))
	mux.HandleFunc("GET /ui/api/state", a.uiAuth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.uiState()) }))
	mux.HandleFunc("POST /ui/api/monitors", a.uiAuth(a.uiPutMonitor))
	mux.HandleFunc("DELETE /ui/api/monitors/{id}", a.uiAuth(a.uiDeleteMonitor))
	mux.HandleFunc("POST /ui/api/monitors/{id}/reset", a.uiAuth(a.uiResetMonitor))
	mux.HandleFunc("POST /ui/api/peers", a.uiAuth(a.uiPutPeer))
	mux.HandleFunc("DELETE /ui/api/peers/{id}", a.uiAuth(a.uiDeletePeer))
	mux.HandleFunc("POST /ui/api/join", a.uiAuth(a.uiJoin))

	// OAuth2 Google Workspace
	mux.HandleFunc("GET /auth/login", a.authLogin)
	mux.HandleFunc("GET /auth/callback", a.authCallback)
	mux.HandleFunc("GET /auth/logout", a.authLogout)

	srv := &http.Server{
		Addr:              a.cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		// HTTP/2 disabilitato: il websocket richiede l'hijack della connessione HTTP/1.1
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	a.log.Printf("web UI e API in ascolto su %s", a.cfg.Listen)
	if a.cfg.TLSCert != "" {
		return srv.ListenAndServeTLS(a.cfg.TLSCert, a.cfg.TLSKey)
	}
	a.log.Printf("ATTENZIONE: TLS non configurato, credenziali e token viaggiano in chiaro")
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
	want := []byte("Bearer " + a.cfg.ClusterToken)
	return func(w http.ResponseWriter, r *http.Request) {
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

// --- autenticazione UI --------------------------------------------------------
// Con OAuth configurato: login Google Workspace. Altrimenti Basic auth admin/cluster_token.
// Il cookie di sessione è firmato con una chiave derivata dal cluster_token: vale su tutti i nodi.

func (a *App) sessionKey() []byte {
	k := sha256.Sum256([]byte("onoda-session|" + a.cfg.ClusterToken))
	return k[:]
}

func (a *App) signSession(email string, exp int64) string {
	payload := email + "|" + time.UnixMilli(exp).UTC().Format(time.RFC3339)
	mac := hmac.New(sha256.New, a.sessionKey())
	mac.Write([]byte(payload))
	return b64(payload) + "." + b64(string(mac.Sum(nil)))
}

func (a *App) sessionEmail(r *http.Request) string {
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
	mac := hmac.New(sha256.New, a.sessionKey())
	mac.Write([]byte(payload))
	if !hmac.Equal(mac.Sum(nil), []byte(gotSig)) {
		return ""
	}
	email, expS, _ := strings.Cut(payload, "|")
	exp, err := time.Parse(time.RFC3339, expS)
	if err != nil || time.Now().After(exp) {
		return ""
	}
	return email
}

func (a *App) uiAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.oauthEnabled() {
			if a.sessionEmail(r) == "" {
				if strings.HasPrefix(r.URL.Path, "/ui/api/") || r.URL.Path == "/ws" {
					httpError(w, http.StatusUnauthorized, "login richiesto")
				} else {
					http.Redirect(w, r, "/auth/login", http.StatusFound)
				}
				return
			}
		} else {
			u, p, ok := r.BasicAuth()
			if !ok || u != "admin" || subtle.ConstantTimeCompare([]byte(p), []byte(a.cfg.ClusterToken)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="onoda"`)
				httpError(w, http.StatusUnauthorized, "login richiesto")
				return
			}
		}
		h(w, r)
	}
}
