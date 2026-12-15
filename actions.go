package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// runAction esegue lo switch del monitor, registra l'esito, lo comunica ai peer e invia l'alert.
func (a *App) runAction(m Monitor) {
	defer a.setActing(m.MonitorsID, false)

	var ok bool
	var msg string
	switch {
	case m.Action == "" || m.Action == "hetzner":
		ok, msg = a.hetznerSwitch(m)
	case strings.HasPrefix(m.Action, "script:"):
		ok, msg = a.runScript(strings.TrimPrefix(m.Action, "script:"), m, "switch")
	default:
		msg = "azione sconosciuta: " + m.Action
	}
	a.log.Printf("[%s] azione %s: ok=%v %s", m.Name, m.Action, ok, msg)
	if ok {
		a.alert("🔴 onoda FAILOVER %s (%s): %s - nodo %s", m.Name, m.URL, msg, a.selfID)
	} else {
		a.alert("⚠️ onoda: failover di %s (%s) NON riuscito: %s - nodo %s", m.Name, m.URL, msg, a.selfID)
	}
	a.recordAction(m, "switch", ok, msg, func(cur *Monitor) { cur.Fail, cur.PeersID = true, a.selfID })
}

// runFailback riporta il failover IP sul master e azzera il flag fail.
func (a *App) runFailback(m Monitor) {
	defer a.setActing(m.MonitorsID, false)

	var ok bool
	var msg string
	switch {
	case m.Action == "" || m.Action == "hetzner":
		ok, msg = a.hetznerFailback(m)
	case strings.HasPrefix(m.Action, "script:"):
		ok, msg = a.runScript(strings.TrimPrefix(m.Action, "script:"), m, "failback")
	default:
		ok, msg = true, "nessuna azione configurata"
	}
	a.log.Printf("[%s] failback: ok=%v %s", m.Name, ok, msg)
	if ok {
		a.alert("🟢 onoda FAILBACK %s (%s): %s - nodo %s", m.Name, m.URL, msg, a.selfID)
	} else {
		a.alert("⚠️ onoda: failback di %s NON riuscito: %s - nodo %s", m.Name, msg, a.selfID)
	}
	a.recordAction(m, "failback", ok, msg, func(cur *Monitor) { cur.Fail, cur.PeersID = false, "" })
}

func (a *App) setActing(id string, v bool) {
	a.mu.Lock()
	a.state(id).acting = v
	a.mu.Unlock()
}

// recordAction salva l'evento e, se ok, applica update al monitor; poi propaga ai peer.
func (a *App) recordAction(m Monitor, kind string, ok bool, msg string, update func(*Monitor)) {
	ev := Event{EventsID: randomHex(8), MonitorsID: m.MonitorsID, PeersID: a.selfID, Dt: nowMs(), Kind: kind, OK: ok, Message: msg}
	out := Dump{Events: []Event{ev}}
	if ok {
		if cur, found := a.db.Monitor(m.MonitorsID); found {
			update(&cur)
			cur.Updated = nowMs()
			out.Monitors = []Monitor{cur}
		}
	}
	if _, err := a.db.Merge(out); err != nil {
		a.log.Printf("[%s] scrittura esito: %v", m.Name, err)
	}
	a.broadcast(out)
	a.hub.notify()
}

// --- Hetzner Robot API (failover IP) ---------------------------------------

func (a *App) robot(m Monitor, method string, form url.Values) (string, int, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, strings.TrimRight(a.opt().RobotURL, "/")+"/failover/"+m.FailoverIP, body)
	if err != nil {
		return "", 0, err
	}
	req.SetBasicAuth(m.RobotUser, m.RobotPass)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	// lo switch lato Hetzner richiede ~90-110 s: la risposta arriva a routing completato
	c := &http.Client{Timeout: 180 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	var r struct {
		Failover struct {
			ActiveServerIP *string `json:"active_server_ip"`
		} `json:"failover"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	_ = json.Unmarshal(data, &r)
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("robot HTTP %d %s %s", resp.StatusCode, r.Error.Code, r.Error.Message)
	}
	if r.Failover.ActiveServerIP == nil {
		return "", resp.StatusCode, nil // non instradato
	}
	return *r.Failover.ActiveServerIP, resp.StatusCode, nil
}

// hetznerRoute instrada il failover IP su to, solo se attualmente punta su from.
func (a *App) hetznerRoute(m Monitor, from, to, label string) (bool, string) {
	if m.FailoverIP == "" || m.MasterIP == "" || m.SlaveIP == "" || m.RobotUser == "" {
		return false, "dati failover/credenziali incompleti"
	}
	active, _, err := a.robot(m, "GET", nil)
	if err != nil {
		return false, "lettura stato: " + err.Error()
	}
	switch active {
	case from:
	case to:
		// già nella posizione voluta: rende innocua una doppia esecuzione
		return true, fmt.Sprintf("%s già instradato sul %s %s", m.FailoverIP, label, to)
	default:
		return false, fmt.Sprintf("active_server_ip=%q non è né master né slave", active)
	}
	if err := a.httpCheck(m.URL, to); err != nil {
		return false, fmt.Sprintf("%s %s non risponde (%v): switch annullato", label, to, err)
	}
	_, code, err := a.robot(m, "POST", url.Values{"active_server_ip": {to}})
	if code == http.StatusConflict {
		return true, fmt.Sprintf("già instradato su %s (409)", to)
	}
	if err != nil {
		return false, "switch: " + err.Error()
	}
	return true, fmt.Sprintf("%s: %s -> %s", m.FailoverIP, from, to)
}

func (a *App) hetznerSwitch(m Monitor) (bool, string) {
	return a.hetznerRoute(m, m.MasterIP, m.SlaveIP, "slave")
}

func (a *App) hetznerFailback(m Monitor) (bool, string) {
	return a.hetznerRoute(m, m.SlaveIP, m.MasterIP, "master")
}

// --- script in actions/ ------------------------------------------------------

// runScript esegue actions/<name> con le variabili ONODA_* e gli argomenti dati.
func (a *App) runScript(name string, m Monitor, kind string, args ...string) (bool, string) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return false, "nome script non valido: " + name
	}
	path := filepath.Join(a.dir, "actions", name)
	if !fileExists(path) {
		return false, "script non trovato: " + path
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = filepath.Join(a.dir, "actions")
	cmd.Env = append(cmd.Environ(),
		"ONODA_KIND="+kind,
		"ONODA_PEER="+a.selfID,
		"ONODA_MONITOR_ID="+m.MonitorsID,
		"ONODA_MONITOR_NAME="+m.Name,
		"ONODA_URL="+m.URL,
		"ONODA_FAILOVER_IP="+m.FailoverIP,
		"ONODA_MASTER_IP="+m.MasterIP,
		"ONODA_SLAVE_IP="+m.SlaveIP,
		fmt.Sprintf("ONODA_FAIL=%v", m.Fail),
		"ONODA_SWITCHED_BY="+m.PeersID,
	)
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if len(msg) > 500 {
		msg = "..." + msg[len(msg)-500:]
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return false, fmt.Sprintf("exit %d: %s", ee.ExitCode(), msg)
		}
		return false, err.Error()
	}
	return true, msg
}

// remindLoop: per i monitor con fail=true commutati da questo nodo esegue lo script di remind
// (di default alert.sh, che riceve il testo come argomento).
func (a *App) remindLoop() {
	for {
		time.Sleep(a.optDur(a.opt().RemindIntervalS))
		for _, m := range a.db.Monitors() {
			if !m.Fail || m.PeersID != a.selfID || m.Remind == "" {
				continue
			}
			text := fmt.Sprintf("⏰ onoda REMIND: %s (%s) è in failover su %s dal nodo %s", m.Name, m.URL, m.SlaveIP, m.PeersID)
			ok, msg := a.runScript(m.Remind, m, "remind", text)
			a.log.Printf("[%s] remind %s: ok=%v %s", m.Name, m.Remind, ok, msg)
			ev := Event{EventsID: randomHex(8), MonitorsID: m.MonitorsID, PeersID: a.selfID, Dt: nowMs(), Kind: "remind", OK: ok, Message: msg}
			_, _ = a.db.Merge(Dump{Events: []Event{ev}})
			a.broadcast(Dump{Events: []Event{ev}})
		}
		a.hub.notify()
	}
}

func (a *App) pruneLoop() {
	for {
		limit := nowMs() - int64(a.opt().RetentionDays)*86400000
		if err := a.db.Prune(limit); err != nil {
			a.log.Printf("pulizia db: %v", err)
		}
		time.Sleep(time.Hour)
	}
}
