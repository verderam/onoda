package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"
)

// MonView: stato di un monitor visto da un nodo (scambiato tra peer).
type MonView struct {
	MonitorsID string `json:"monitors_id"`
	Up         bool   `json:"up"`
	Down       bool   `json:"down"`
	Dt         int64  `json:"dt"`
	LastCheck  int64  `json:"last_check"`
	LastErr    string `json:"last_err,omitempty"`
}

type StatusResp struct {
	PeersID  string    `json:"peers_id"`
	Now      int64     `json:"now"`
	Monitors []MonView `json:"monitors"`
}

type PeerView struct {
	Reachable bool               `json:"reachable"`
	LastSeen  int64              `json:"last_seen"`
	Err       string             `json:"err,omitempty"`
	Monitors  map[string]MonView `json:"monitors"`
}

// peerClient: timeout per richiesta impostato in peerCall (dipende dalle opzioni).
func (a *App) peerClient() *http.Client {
	if a.opt().TLSSkipVerify {
		return &http.Client{Transport: a.transports[1]}
	}
	return &http.Client{Transport: a.transports[0]}
}

func (a *App) localStatus() StatusResp {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := StatusResp{PeersID: a.selfID, Now: nowMs()}
	for id, st := range a.states {
		r.Monitors = append(r.Monitors, MonView{MonitorsID: id, Up: st.Up, Down: st.Down, Dt: st.DownDt, LastCheck: st.LastCheck, LastErr: st.LastErr})
	}
	return r
}

// peerCall esegue una chiamata autenticata all'API di un peer.
func (a *App) peerCall(method, baseURL, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.optDur(a.opt().TimeoutS)+5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.opt().ClusterToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.peerClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(b))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (a *App) otherPeers() []Peer {
	var out []Peer
	for _, p := range a.db.Peers() {
		if p.PeersID != a.selfID {
			out = append(out, p)
		}
	}
	return out
}

// broadcast invia (best effort, in background) dati del db a tutti gli altri peer.
func (a *App) broadcast(d Dump) {
	for _, p := range a.otherPeers() {
		go func(p Peer) {
			if err := a.peerCall("POST", p.URL, "/api/v1/sync", d, nil); err != nil {
				a.log.Printf("sync verso %s fallito: %v", p.PeersID, err)
			}
		}(p)
	}
}

// pullFrom scarica il db di un peer e lo fonde con quello locale.
func (a *App) pullFrom(baseURL string) error {
	var d Dump
	if err := a.peerCall("GET", baseURL, "/api/v1/dump", nil, &d); err != nil {
		return err
	}
	return a.mergeRemote(d)
}

func (a *App) mergeRemote(d Dump) error {
	// non reimportare dati già eliminati dalla retention
	limit := nowMs() - int64(a.opt().RetentionDays)*86400000
	downs, events := d.Downs[:0], d.Events[:0]
	for _, x := range d.Downs {
		if x.Dt >= limit {
			downs = append(downs, x)
		}
	}
	for _, x := range d.Events {
		if x.Dt >= limit {
			events = append(events, x)
		}
	}
	d.Downs, d.Events = downs, events
	changed, err := a.db.Merge(d)
	if changed {
		if len(d.Options) > 0 {
			if err := a.loadOptions(); err != nil {
				a.log.Printf("ricarica opzioni: %v", err)
			}
		}
		a.hub.notify()
	}
	return err
}

// clusterLoop: polling dello stato dei peer e sincronizzazione periodica del db.
func (a *App) clusterLoop() {
	var lastSync time.Time
	for ; ; time.Sleep(a.optDur(a.opt().CheckIntervalS)) {
		doSync := time.Since(lastSync) >= a.optDur(a.opt().SyncIntervalS)
		if doSync {
			lastSync = time.Now()
		}
		var wg sync.WaitGroup
		for _, p := range a.otherPeers() {
			wg.Add(1)
			go func(p Peer) {
				defer wg.Done()
				var s StatusResp
				err := a.peerCall("GET", p.URL, "/api/v1/status", nil, &s)
				a.mu.Lock()
				v, ok := a.peerViews[p.PeersID]
				if !ok {
					v = &PeerView{}
					a.peerViews[p.PeersID] = v
				}
				wasReachable := v.Reachable
				if err != nil {
					v.Reachable, v.Err = false, err.Error()
				} else {
					v.Reachable, v.Err, v.LastSeen = true, "", nowMs()
					v.Monitors = map[string]MonView{}
					for _, mv := range s.Monitors {
						v.Monitors[mv.MonitorsID] = mv
					}
				}
				a.mu.Unlock()
				if wasReachable != (err == nil) {
					if err != nil {
						a.log.Printf("peer %s irraggiungibile: %v", p.PeersID, err)
					} else {
						a.log.Printf("peer %s raggiungibile", p.PeersID)
					}
				}
				if err == nil && doSync {
					if err := a.pullFrom(p.URL); err != nil {
						a.log.Printf("pull da %s fallito: %v", p.PeersID, err)
					}
				}
			}(p)
		}
		wg.Wait()
		a.hub.notify()
	}
}

type candidate struct {
	peersID string
	dt      int64
}

// evaluate decide se agire su un monitor in down:
//  1. la maggioranza dei peer configurati deve essere raggiungibile (quorum);
//  2. il down deve essere confermato dalla maggioranza dei nodi raggiungibili;
//  3. agisce solo il nodo con il dt di rilevamento più basso (a parità, peers_id minore).
func (a *App) evaluate(monitorsID string) {
	m, ok := a.db.Monitor(monitorsID)
	if !ok || m.Deleted || m.Fail || m.Action == "none" {
		return
	}
	now := nowMs()
	o := a.opt()
	fresh := int64(o.CheckIntervalS) * 3000
	peers := a.db.Peers()

	a.mu.Lock()
	st := a.state(monitorsID)
	if !st.Down || st.acting || now-st.LastAttempt < int64(o.RetryAfterS)*1000 {
		a.mu.Unlock()
		return
	}
	reachable := 1
	cands := []candidate{{a.selfID, st.DownDt}}
	for _, p := range peers {
		if p.PeersID == a.selfID {
			continue
		}
		v := a.peerViews[p.PeersID]
		if v == nil || !v.Reachable || now-v.LastSeen > fresh {
			continue
		}
		reachable++
		if mv, ok := v.Monitors[monitorsID]; ok && mv.Down {
			cands = append(cands, candidate{p.PeersID, mv.Dt})
		}
	}
	total := len(peers)
	var decision string
	act := false
	if reachable*2 <= total || len(cands)*2 <= reachable {
		st.leaderRuns = 0
	}
	switch {
	case reachable*2 <= total:
		decision = fmt.Sprintf("quorum assente: %d/%d nodi raggiungibili", reachable, total)
	case len(cands)*2 <= reachable:
		decision = fmt.Sprintf("down non confermato: %d/%d nodi raggiungibili", len(cands), reachable)
	default:
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].dt != cands[j].dt {
				return cands[i].dt < cands[j].dt
			}
			return cands[i].peersID < cands[j].peersID
		})
		if cands[0].peersID == a.selfID {
			// agisce solo se risulta leader in due valutazioni consecutive:
			// lascia il tempo ai down degli altri nodi di propagarsi (riduce il doppio leader)
			st.leaderRuns++
			if st.leaderRuns >= 2 {
				decision = fmt.Sprintf("confermato %d/%d: agisco io", len(cands), reachable)
				act = true
				st.acting, st.LastAttempt, st.leaderRuns = true, now, 0
			} else {
				decision = fmt.Sprintf("confermato %d/%d: leader, attendo conferma", len(cands), reachable)
			}
		} else {
			st.leaderRuns = 0
			decision = fmt.Sprintf("confermato %d/%d: agisce %s", len(cands), reachable, cands[0].peersID)
		}
	}
	changed := decision != st.Decision
	st.Decision = decision
	a.mu.Unlock()

	if changed {
		a.log.Printf("[%s] %s", m.Name, decision)
		a.hub.notify()
	}
	if act {
		go a.runAction(m)
	}
}
