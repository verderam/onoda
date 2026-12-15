package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Tutti i parametri stanno nella tabella options del db (nessun file di configurazione).
// Ogni record ha un nome e un valore JSON:
//   - peers_id vuoto  -> valore comune a tutti i nodi;
//   - peers_id valorizzato -> valore specifico di quel nodo, prevale su quello comune.
// I record sono replicati su tutti i peer (last-writer-wins su updated).

type Opt struct {
	PeersID string          `json:"peers_id,omitempty"`
	Name    string          `json:"name"`
	Value   json.RawMessage `json:"value"`
	Updated int64           `json:"updated"`
	Deleted bool            `json:"deleted,omitempty"` // tombstone (es. rimozione di un valore del nodo)
}

func (o Opt) key() string { return o.PeersID + "|" + o.Name }

// Options: valori risolti per questo nodo (comune + eventuale valore del nodo).
type Options struct {
	// rete e sicurezza
	APIListen     string `json:"api_listen"`      // API tra peer (pubblica)
	UIListen      string `json:"ui_listen"`       // web UI (solo interna)
	TLSCert       string `json:"tls_cert"`        // TLS per le API tra peer (percorso file)
	TLSKey        string `json:"tls_key"`         //
	TLSSkipVerify bool   `json:"tls_skip_verify"` // solo per certificati self-signed tra peer
	ClusterToken  string `json:"cluster_token"`   // segreto condiviso: autentica le API tra peer
	// monitoraggio
	CheckIntervalS  int      `json:"check_interval_s"`
	TimeoutS        int      `json:"timeout_s"`
	DownAfterS      int      `json:"down_after_s"`      // down continuativo prima di dichiarare il disservizio
	RetryAfterS     int      `json:"retry_after_s"`     // attesa prima di ritentare un'azione fallita
	RemindIntervalS int      `json:"remind_interval_s"` // intervallo del remind
	SyncIntervalS   int      `json:"sync_interval_s"`   // pull periodico del db dai peer
	RetentionDays   int      `json:"retention_days"`    // pulizia di downs/events
	WebProbes       []string `json:"web_probes"`        // verifica della rete locale
	RobotURL        string   `json:"robot_url"`
	// alert
	TelegramCID   string `json:"telegram_cid"`
	TelegramToken string `json:"telegram_token"`
	// login Google Workspace (opzionale, sostituisce quello locale)
	OAuthClientID      string   `json:"oauth_client_id"`
	OAuthClientSecret  string   `json:"oauth_client_secret"`
	OAuthRedirectURL   string   `json:"oauth_redirect_url"` // default http://localhost:<porta ui>/auth/callback
	OAuthAllowedDomain string   `json:"oauth_allowed_domain"`
	OAuthAllowedEmails []string `json:"oauth_allowed_emails"`
}

// secretOpts: mai inviati al browser.
var secretOpts = map[string]bool{"cluster_token": true, "telegram_token": true, "oauth_client_secret": true}

// restartOpts: richiedono il riavvio del servizio.
var restartOpts = map[string]bool{"api_listen": true, "ui_listen": true, "tls_cert": true, "tls_key": true}

func defaultOptions() Options {
	return Options{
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

// toRaw scompone Options in nome -> valore JSON.
func toRaw(o Options) map[string]json.RawMessage {
	b, _ := json.Marshal(o)
	m := map[string]json.RawMessage{}
	_ = json.Unmarshal(b, &m)
	return m
}

var optNames = func() map[string]bool {
	m := map[string]bool{}
	for k := range toRaw(defaultOptions()) {
		m[k] = true
	}
	return m
}()

// resolve calcola le opzioni effettive di un nodo: default < comuni < del nodo.
func resolve(opts []Opt, peersID string) Options {
	o := defaultOptions()
	apply := func(x Opt) {
		b, _ := json.Marshal(map[string]json.RawMessage{x.Name: x.Value})
		tmp := o
		if json.Unmarshal(b, &tmp) == nil { // un valore malformato non invalida gli altri
			o = tmp
		}
	}
	for _, x := range opts {
		if x.PeersID == "" && !x.Deleted {
			apply(x)
		}
	}
	for _, x := range opts {
		if peersID != "" && x.PeersID == peersID && !x.Deleted {
			apply(x)
		}
	}
	return o
}

func (o Options) validate() error {
	switch {
	case len(o.ClusterToken) < 16:
		return errors.New("cluster_token troppo corto (min 16 caratteri)")
	case o.APIListen == "" || o.UIListen == "":
		return errors.New("porte di ascolto mancanti")
	case (o.TLSCert == "") != (o.TLSKey == ""):
		return errors.New("tls_cert e tls_key vanno impostati insieme")
	case o.CheckIntervalS < 1 || o.TimeoutS < 1 || o.DownAfterS < 0 || o.RetryAfterS < 0:
		return errors.New("intervalli non validi")
	case o.RemindIntervalS < 60 || o.SyncIntervalS < 5 || o.RetentionDays < 1:
		return errors.New("remind ≥ 60 s, sync ≥ 5 s, retention ≥ 1 giorno")
	case o.TelegramCID != "" && !reCID.MatchString(o.TelegramCID):
		return errors.New("chat id Telegram non valido")
	case o.TelegramToken != "" && !reTKN.MatchString(o.TelegramToken):
		return errors.New("token Telegram non valido")
	}
	for _, l := range []string{o.APIListen, o.UIListen} {
		if _, _, err := net.SplitHostPort(l); err != nil {
			return fmt.Errorf("indirizzo di ascolto %q non valido", l)
		}
	}
	if u, err := url.Parse(o.RobotURL); err != nil || u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("robot_url non valido")
	}
	return nil
}

var (
	reCID = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z0-9_]{5,32})$`)
	reTKN = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,64}$`)
)

// seedOptions inserisce nel db i valori comuni di default mancanti (updated=0: qualunque
// valore ricevuto da un peer prevale). Il cluster_token iniziale è casuale.
func (a *App) seedOptions() error {
	var opts []Opt
	for name, v := range toRaw(defaultOptions()) {
		if name == "cluster_token" {
			v, _ = json.Marshal(randomHex(32))
		}
		opts = append(opts, Opt{Name: name, Value: v})
	}
	return a.db.SeedOpts(opts)
}

// opt ritorna i parametri effettivi di questo nodo.
func (a *App) opt() Options {
	a.optMu.RLock()
	defer a.optMu.RUnlock()
	return a.options
}

func (a *App) optDur(s int) time.Duration { return time.Duration(s) * time.Second }

// loadOptions rilegge le opzioni dal db e rigenera lo script di alert se necessario.
func (a *App) loadOptions() error {
	o := resolve(a.db.Opts(), a.selfID)
	a.optMu.Lock()
	prev := a.options
	a.options = o
	a.optMu.Unlock()
	if prev.TelegramCID != o.TelegramCID || prev.TelegramToken != o.TelegramToken || !fileExists(a.alertPath()) {
		if err := a.writeAlertScript(o); err != nil {
			a.log.Printf("generazione script di alert: %v", err)
		}
	}
	for name := range restartOpts {
		if a.running && string(toRaw(prev)[name]) != string(toRaw(o)[name]) {
			a.log.Printf("opzione %s modificata: riavviare il servizio per applicarla", name)
		}
	}
	return nil
}

// setOpts scrive record di opzioni (peersID vuoto = comuni) dopo aver validato il risultato.
func (a *App) setOpts(peersID string, values map[string]json.RawMessage, del []string) ([]Opt, error) {
	cur := a.db.Opts()
	now := nowMs()
	var changed []Opt
	for name, v := range values {
		if !optNames[name] {
			return nil, fmt.Errorf("opzione sconosciuta: %s", name)
		}
		changed = append(changed, Opt{PeersID: peersID, Name: name, Value: v, Updated: now})
	}
	for _, name := range del {
		changed = append(changed, Opt{PeersID: peersID, Name: name, Value: json.RawMessage("null"), Updated: now, Deleted: true})
	}
	// valida le opzioni risultanti per ogni nodo interessato
	next := append(append([]Opt(nil), cur...), changed...)
	ids := []string{a.selfID}
	if peersID == "" {
		for _, p := range a.db.Peers() {
			ids = append(ids, p.PeersID)
		}
	}
	for _, id := range ids {
		if err := resolve(lastWins(next), id).validate(); err != nil {
			return nil, err
		}
	}
	if _, err := a.db.Merge(Dump{Options: changed}); err != nil {
		return nil, err
	}
	return changed, a.loadOptions()
}

// lastWins tiene, per ogni chiave, il record più recente (in ordine di lista a parità).
func lastWins(opts []Opt) []Opt {
	m := map[string]Opt{}
	for _, o := range opts {
		if cur, ok := m[o.key()]; !ok || o.Updated >= cur.Updated {
			m[o.key()] = o
		}
	}
	out := make([]Opt, 0, len(m))
	for _, o := range m {
		out = append(out, o)
	}
	return out
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// --- alert Telegram -----------------------------------------------------------

const alertScriptName = "alert.sh"

func (a *App) alertPath() string { return filepath.Join(a.dir, "actions", alertScriptName) }

func (a *App) writeAlertScript(o Options) error {
	// i valori finiscono in uno script di shell: solo caratteri sicuri
	if (o.TelegramCID != "" && !reCID.MatchString(o.TelegramCID)) || (o.TelegramToken != "" && !reTKN.MatchString(o.TelegramToken)) {
		return errors.New("valori Telegram non validi, script non generato")
	}
	script := fmt.Sprintf(`#!/bin/sh
# Script di alert generato da onoda (web UI > Opzioni): viene riscritto a ogni salvataggio.
# Uso: alert.sh <testo>
CID="%s" # Logs
TKN="%s"
[ -n "$CID" ] && [ -n "$TKN" ] || { echo "alert Telegram non configurato" >&2; exit 1; }
curl -sSf -X POST "https://api.telegram.org/bot$TKN/sendMessage" -d chat_id="$CID" --data-urlencode text="$*" >/dev/null
`, o.TelegramCID, o.TelegramToken)
	tmp := a.alertPath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(script), 0o700); err != nil {
		return err
	}
	return os.Rename(tmp, a.alertPath())
}

// alert invia un messaggio tramite actions/alert.sh (in background, best effort).
func (a *App) alert(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	go func() {
		ok, msg := a.runScript(alertScriptName, Monitor{}, "alert", text)
		if !ok {
			a.log.Printf("alert non inviato: %s", msg)
		}
	}()
}

// --- UI: opzioni e sync --------------------------------------------------------

type uiOptRow struct {
	Name     string          `json:"name"`
	Common   json.RawMessage `json:"common"`
	Node     json.RawMessage `json:"node,omitempty"` // valore specifico di questo nodo, se presente
	Secret   bool            `json:"secret,omitempty"`
	IsSet    bool            `json:"is_set,omitempty"` // per i segreti: valore presente
	Restart  bool            `json:"restart,omitempty"`
	NodeOnly bool            `json:"node_hint,omitempty"` // di solito specifico del nodo
}

// uiOptions: elenco di tutte le opzioni con valore comune e valore del nodo corrente.
func (a *App) uiOptions() []uiOptRow {
	common, node := map[string]Opt{}, map[string]Opt{}
	for _, o := range a.db.Opts() {
		if o.Deleted {
			continue
		}
		if o.PeersID == "" {
			common[o.Name] = o
		} else if o.PeersID == a.selfID {
			node[o.Name] = o
		}
	}
	def := toRaw(defaultOptions())
	var rows []uiOptRow
	for name := range optNames {
		r := uiOptRow{Name: name, Common: def[name], Secret: secretOpts[name], Restart: restartOpts[name], NodeOnly: restartOpts[name]}
		if c, ok := common[name]; ok {
			r.Common = c.Value
		}
		if n, ok := node[name]; ok {
			r.Node = n.Value
		}
		if r.Secret {
			r.IsSet = string(r.Common) != `""` && string(r.Common) != "null" || r.Node != nil
			r.Common, r.Node = json.RawMessage(`""`), nil
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	return rows
}

// uiPutOptions: {"scope":"common"|"node", "values":{nome: valore}, "delete":[nomi]}.
// Salva e invia TUTTA la configurazione (opzioni, peer, monitor) a ogni peer.
func (a *App) uiPutOptions(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Scope  string                     `json:"scope"`
		Values map[string]json.RawMessage `json:"values"`
		Delete []string                   `json:"delete"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	peersID := ""
	if in.Scope == "node" {
		peersID = a.selfID
	}
	if _, ok := in.Values["cluster_token"]; ok {
		httpError(w, http.StatusBadRequest, "il cluster_token si imposta solo con Join o con -install -token")
		return
	}
	for name, v := range in.Values {
		if secretOpts[name] && (string(v) == `""` || string(v) == "null") {
			delete(in.Values, name) // segreto lasciato vuoto: invariato
		}
	}
	if _, err := a.setOpts(peersID, in.Values, in.Delete); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.hub.notify()
	writeJSON(w, map[string]any{"ok": true, "peers": a.pushAll(a.configDump())})
}

func (a *App) uiGetToken(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]string{"cluster_token": a.opt().ClusterToken})
}

// configDump: tutti i parametri di configurazione (senza downs/events).
func (a *App) configDump() Dump {
	d := a.db.Dump()
	d.Downs, d.Events = nil, nil
	return d
}

// pushAll invia d a tutti gli altri peer e attende gli esiti (peers_id -> "ok" o errore).
func (a *App) pushAll(d Dump) map[string]string {
	res := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range a.otherPeers() {
		wg.Add(1)
		go func(p Peer) {
			defer wg.Done()
			r := "ok"
			if err := a.peerCall("POST", p.URL, "/api/v1/sync", d, nil); err != nil {
				r = err.Error()
			}
			mu.Lock()
			res[p.PeersID] = r
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return res
}

// uiSync: sync completo immediato, invio dell'intero db a tutti i peer e pull dai peer.
func (a *App) uiSync(w http.ResponseWriter, r *http.Request) {
	res := a.pushAll(a.db.Dump())
	for _, p := range a.otherPeers() {
		if res[p.PeersID] == "ok" {
			if err := a.pullFrom(p.URL); err != nil {
				res[p.PeersID] = "push ok, pull: " + err.Error()
			}
		}
	}
	a.hub.notify()
	writeJSON(w, map[string]any{"ok": true, "peers": res})
}

func (a *App) uiTestAlert(w http.ResponseWriter, r *http.Request) {
	ok, msg := a.runScript(alertScriptName, Monitor{}, "alert", fmt.Sprintf("onoda: test alert dal nodo %s", a.selfID))
	if !ok {
		httpError(w, http.StatusBadGateway, "invio fallito: "+msg)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (o Options) oauthEnabled() bool { return o.OAuthClientID != "" && o.OAuthClientSecret != "" }

func trimURL(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }
