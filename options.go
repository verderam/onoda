package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Options: parametri di cluster, record unico "cluster" nella tabella options.
// Replicati su tutti i peer con last-writer-wins su Updated.
type Options struct {
	CheckIntervalS  int      `json:"check_interval_s"`
	TimeoutS        int      `json:"timeout_s"`
	DownAfterS      int      `json:"down_after_s"`      // down continuativo prima di dichiarare il disservizio
	RetryAfterS     int      `json:"retry_after_s"`     // attesa prima di ritentare un'azione fallita
	RemindIntervalS int      `json:"remind_interval_s"` // intervallo del remind
	SyncIntervalS   int      `json:"sync_interval_s"`   // pull periodico del db dai peer
	RetentionDays   int      `json:"retention_days"`    // pulizia di downs/events
	WebProbes       []string `json:"web_probes"`        // verifica della rete locale
	RobotURL        string   `json:"robot_url"`
	TelegramCID     string   `json:"telegram_cid"`
	TelegramToken   string   `json:"telegram_token,omitempty"`
	Updated         int64    `json:"updated"`
}

func defaultOptions() Options {
	return Options{
		CheckIntervalS:  10,
		TimeoutS:        5,
		DownAfterS:      60,
		RetryAfterS:     900,
		RemindIntervalS: 3600,
		SyncIntervalS:   60,
		RetentionDays:   30,
		WebProbes:       []string{"https://www.google.com", "https://www.cloudflare.com", "https://www.microsoft.com"},
		RobotURL:        "https://robot-ws.your-server.de",
		Updated:         0, // qualunque configurazione ricevuta da un peer prevale sui default
	}
}

func (o Options) validate() error {
	switch {
	case o.CheckIntervalS < 1 || o.TimeoutS < 1 || o.DownAfterS < 0 || o.RetryAfterS < 0:
		return errors.New("intervalli non validi")
	case o.RemindIntervalS < 60 || o.SyncIntervalS < 5 || o.RetentionDays < 1:
		return errors.New("remind ≥ 60 s, sync ≥ 5 s, retention ≥ 1 giorno")
	case o.TelegramCID != "" && !reCID.MatchString(o.TelegramCID):
		return errors.New("chat id Telegram non valido")
	case o.TelegramToken != "" && !reTKN.MatchString(o.TelegramToken):
		return errors.New("token Telegram non valido")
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

// opt ritorna i parametri di cluster correnti.
func (a *App) opt() Options {
	a.optMu.RLock()
	defer a.optMu.RUnlock()
	return a.options
}

func (a *App) optDur(s int) time.Duration { return time.Duration(s) * time.Second }

// loadOptions carica le opzioni dal db (creandole con i default se assenti),
// e rigenera lo script di alert se il contenuto Telegram è cambiato.
func (a *App) loadOptions() error {
	o, ok := a.db.Options()
	if !ok {
		o = defaultOptions()
		if err := a.db.PutOptions(o); err != nil {
			return err
		}
	}
	a.optMu.Lock()
	prev := a.options
	a.options = o
	a.optMu.Unlock()
	if prev.TelegramCID != o.TelegramCID || prev.TelegramToken != o.TelegramToken || !fileExists(a.alertPath()) {
		if err := a.writeAlertScript(o); err != nil {
			a.log.Printf("generazione script di alert: %v", err)
		}
	}
	return nil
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

type uiOptions struct {
	Options
	HasToken bool `json:"has_token"`
}

func (a *App) uiGetOptions(w http.ResponseWriter, r *http.Request) {
	o := a.opt()
	out := uiOptions{Options: o, HasToken: o.TelegramToken != ""}
	out.TelegramToken = ""
	writeJSON(w, out)
}

// uiPutOptions salva le opzioni e invia TUTTA la configurazione (opzioni, peer, monitor) a ogni peer.
func (a *App) uiPutOptions(w http.ResponseWriter, r *http.Request) {
	var in Options
	if !decodeBody(w, r, &in) {
		return
	}
	cur := a.opt()
	if in.TelegramToken == "" {
		in.TelegramToken = cur.TelegramToken // token non modificato
	}
	in.TelegramCID = strings.TrimSpace(in.TelegramCID)
	var probes []string
	for _, p := range in.WebProbes {
		if p = strings.TrimSpace(p); p != "" {
			probes = append(probes, p)
		}
	}
	in.WebProbes = probes
	if err := in.validate(); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	in.Updated = nowMs()
	if _, err := a.db.Merge(Dump{Options: &in}); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := a.loadOptions(); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.hub.notify()
	writeJSON(w, map[string]any{"ok": true, "peers": a.pushAll(a.configDump())})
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
