package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// MonState è lo stato locale (non replicato) di un monitor su questo nodo.
type MonState struct {
	Up          bool   `json:"up"`
	LastCheck   int64  `json:"last_check"`
	LastErr     string `json:"last_err,omitempty"`
	FailSince   int64  `json:"fail_since,omitempty"`
	Down        bool   `json:"down"`         // disservizio dichiarato da questo nodo
	DownDt      int64  `json:"down_dt"`      // istante della dichiarazione (ms)
	Decision    string `json:"decision"`     // ultimo esito della valutazione di cluster
	LastAttempt int64  `json:"last_attempt"` // ultimo tentativo di azione
	checking    bool
	acting      bool
	leaderRuns  int // valutazioni consecutive in cui questo nodo risulta leader
}

func (a *App) state(id string) *MonState {
	st, ok := a.states[id]
	if !ok {
		st = &MonState{}
		a.states[id] = st
	}
	return st
}

func (a *App) monitorLoop() {
	t := time.NewTicker(time.Duration(a.cfg.CheckIntervalS) * time.Second)
	defer t.Stop()
	for ; ; <-t.C {
		for _, m := range a.db.Monitors() {
			a.mu.Lock()
			st := a.state(m.MonitorsID)
			busy := st.checking
			st.checking = true
			a.mu.Unlock()
			if !busy {
				go func(m Monitor) {
					a.checkMonitor(m)
					a.mu.Lock()
					a.state(m.MonitorsID).checking = false
					a.mu.Unlock()
				}(m)
			}
		}
	}
}

// httpCheck esegue una GET; se forceIP è valorizzato, la connessione va a quell'IP
// mantenendo host/SNI dell'URL (equivalente di curl --resolve).
func (a *App) httpCheck(rawURL, forceIP string) error {
	tr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{}}
	if forceIP != "" {
		u, err := url.Parse(rawURL)
		if err != nil {
			return err
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
		}
		d := &net.Dialer{}
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, net.JoinHostPort(forceIP, port))
		}
	}
	c := &http.Client{Timeout: time.Duration(a.cfg.TimeoutS) * time.Second, Transport: tr}
	resp, err := c.Get(rawURL)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func (a *App) checkMonitor(m Monitor) {
	err := a.httpCheck(m.URL, "")
	now := nowMs()

	a.mu.Lock()
	st := a.state(m.MonitorsID)
	st.LastCheck = now
	if err == nil {
		if st.Down {
			a.log.Printf("[%s] servizio di nuovo UP", m.Name)
		}
		*st = MonState{Up: true, LastCheck: now, checking: st.checking, acting: st.acting, LastAttempt: st.LastAttempt}
		a.mu.Unlock()
		return
	}
	st.Up, st.LastErr = false, err.Error()
	if st.FailSince == 0 {
		st.FailSince = now
		a.log.Printf("[%s] check fallito: %v", m.Name, err)
	}
	declare := !st.Down && now-st.FailSince >= int64(a.cfg.DownAfterS)*1000
	a.mu.Unlock()

	if declare {
		if !a.networkOK() {
			return // errore di rete locale: già registrato da networkOK
		}
		a.mu.Lock()
		st.Down, st.DownDt = true, now
		a.mu.Unlock()
		d := Down{MonitorsID: m.MonitorsID, PeersID: a.selfID, Dt: now}
		d.DownsID = downKey(d.MonitorsID, d.PeersID, d.Dt)
		if _, err := a.db.Merge(Dump{Downs: []Down{d}}); err != nil {
			a.log.Printf("[%s] scrittura down: %v", m.Name, err)
		}
		a.log.Printf("[%s] DOWN dichiarato (dt=%d), notifico i peer", m.Name, now)
		a.broadcast(Dump{Downs: []Down{d}})
		a.hub.notify()
	}

	a.mu.Lock()
	down := st.Down
	a.mu.Unlock()
	if down {
		a.evaluate(m.MonitorsID)
	}
}

// networkOK verifica la rete locale: true se risponde la maggioranza dei web_probes.
func (a *App) networkOK() bool {
	probes := a.cfg.WebProbes
	if len(probes) == 0 {
		return true
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	var ko []string
	for _, p := range probes {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			err := a.httpCheck(p, "")
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
			} else {
				ko = append(ko, p)
			}
		}(p)
	}
	wg.Wait()
	if ok*2 > len(probes) {
		return true
	}
	a.log.Printf("ERRORE RETE: web probe %d/%d ok (KO: %s), gateway %s: nessuna segnalazione",
		ok, len(probes), strings.Join(ko, " "), defaultGateway())
	return false
}

// defaultGateway legge il gateway IPv4 da /proc/net/route (solo Linux).
func defaultGateway() string {
	data, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return "n/d"
	}
	for _, line := range strings.Split(string(data), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) > 2 && f[1] == "00000000" && f[2] != "00000000" {
			var b [4]byte
			if _, err := fmt.Sscanf(f[2], "%02x%02x%02x%02x", &b[3], &b[2], &b[1], &b[0]); err == nil {
				return net.IP(b[:]).String()
			}
		}
	}
	return "n/d"
}
