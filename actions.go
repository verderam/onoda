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

// runAction esegue l'azione del monitor, registra l'esito e lo comunica ai peer.
func (a *App) runAction(m Monitor) {
	defer func() {
		a.mu.Lock()
		a.state(m.MonitorsID).acting = false
		a.mu.Unlock()
	}()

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

	ev := Event{EventsID: randomHex(8), MonitorsID: m.MonitorsID, PeersID: a.selfID, Dt: nowMs(), Kind: "switch", OK: ok, Message: msg}
	out := Dump{Events: []Event{ev}}
	if ok {
		if cur, found := a.db.Monitor(m.MonitorsID); found {
			cur.Fail, cur.PeersID, cur.Updated = true, a.selfID, nowMs()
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
	req, err := http.NewRequest(method, a.cfg.RobotURL+"/failover/"+m.FailoverIP, body)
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

func (a *App) hetznerSwitch(m Monitor) (bool, string) {
	if m.FailoverIP == "" || m.MasterIP == "" || m.SlaveIP == "" || m.RobotUser == "" {
		return false, "dati failover/credenziali incompleti"
	}
	active, _, err := a.robot(m, "GET", nil)
	if err != nil {
		return false, "lettura stato: " + err.Error()
	}
	// solo master -> slave: se l'IP è già sullo slave non si torna indietro
	// (rende innocua un'eventuale doppia esecuzione da parte di due nodi)
	switch active {
	case m.MasterIP:
	case m.SlaveIP:
		return true, fmt.Sprintf("%s già instradato sullo slave %s", m.FailoverIP, m.SlaveIP)
	default:
		return false, fmt.Sprintf("active_server_ip=%q non è né master né slave", active)
	}
	target := m.SlaveIP
	if err := a.httpCheck(m.URL, target); err != nil {
		return false, fmt.Sprintf("destinazione %s non risponde (%v): switch annullato", target, err)
	}
	_, code, err := a.robot(m, "POST", url.Values{"active_server_ip": {target}})
	if code == http.StatusConflict {
		return true, fmt.Sprintf("già instradato su %s (409)", target)
	}
	if err != nil {
		return false, "switch: " + err.Error()
	}
	return true, fmt.Sprintf("%s: %s -> %s", m.FailoverIP, active, target)
}

// --- script in actions/ ------------------------------------------------------

func (a *App) runScript(name string, m Monitor, kind string) (bool, string) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return false, "nome script non valido: " + name
	}
	path := filepath.Join(a.dir, "actions", name)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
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

// remindLoop: per i monitor con fail=true commutati da questo nodo esegue lo script di remind.
func (a *App) remindLoop() {
	t := time.NewTicker(time.Duration(a.cfg.RemindIntervalS) * time.Second)
	defer t.Stop()
	for range t.C {
		for _, m := range a.db.Monitors() {
			if !m.Fail || m.PeersID != a.selfID || m.Remind == "" {
				continue
			}
			ok, msg := a.runScript(m.Remind, m, "remind")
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
		limit := nowMs() - int64(a.cfg.RetentionDays)*86400000
		if err := a.db.Prune(limit); err != nil {
			a.log.Printf("pulizia db: %v", err)
		}
		time.Sleep(time.Hour)
	}
}
