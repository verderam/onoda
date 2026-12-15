package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

type uiPeer struct {
	Peer
	Self bool `json:"self"`
	PeerView
}

type uiMonitor struct {
	Monitor
	HasPass bool               `json:"has_pass"`
	Local   MonState           `json:"local"`
	Views   map[string]MonView `json:"views"` // vista dei peer remoti
}

type uiStateResp struct {
	SelfID   string      `json:"self_id"`
	EgressIP string      `json:"egress_ip"`
	Now      int64       `json:"now"`
	Peers    []uiPeer    `json:"peers"`
	Monitors []uiMonitor `json:"monitors"`
	Downs    []Down      `json:"downs"`
	Events   []Event     `json:"events"`
	Options  []uiOptRow  `json:"options"`
}

func (a *App) uiState() uiStateResp {
	peers, mons := a.db.Peers(), a.db.Monitors()
	uo := a.uiOptions()
	a.mu.Lock()
	defer a.mu.Unlock()
	s := uiStateResp{SelfID: a.selfID, EgressIP: a.egressIP, Now: nowMs(),
		Downs: a.db.RecentDowns(30), Events: a.db.RecentEvents(30), Options: uo}
	for _, p := range peers {
		up := uiPeer{Peer: p, Self: p.PeersID == a.selfID}
		if up.Self {
			up.Reachable, up.LastSeen = true, nowMs()
		} else if v := a.peerViews[p.PeersID]; v != nil {
			up.PeerView = *v
			up.PeerView.Monitors = nil
		}
		s.Peers = append(s.Peers, up)
	}
	for _, m := range mons {
		um := uiMonitor{Monitor: m, HasPass: m.RobotPass != "", Views: map[string]MonView{}}
		um.RobotPass = "" // mai verso il browser
		if st := a.states[m.MonitorsID]; st != nil {
			um.Local = *st
		}
		for pid, v := range a.peerViews {
			if mv, ok := v.Monitors[m.MonitorsID]; ok && v.Reachable {
				um.Views[pid] = mv
			}
		}
		s.Monitors = append(s.Monitors, um)
	}
	return s
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// saveAndSync salva localmente e propaga ai peer.
func (a *App) saveAndSync(d Dump) error {
	if _, err := a.db.Merge(d); err != nil {
		return err
	}
	a.broadcast(d)
	a.hub.notify()
	return nil
}

func (a *App) uiPutMonitor(w http.ResponseWriter, r *http.Request) {
	var in Monitor
	if !decodeBody(w, r, &in) {
		return
	}
	if u, err := url.Parse(in.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		httpError(w, http.StatusBadRequest, "url non valido")
		return
	}
	if in.Action == "" {
		in.Action = "hetzner"
	}
	if in.Action != "hetzner" && in.Action != "none" && !strings.HasPrefix(in.Action, "script:") {
		httpError(w, http.StatusBadRequest, "action: hetzner | none | script:<nome>")
		return
	}
	if in.MonitorsID == "" {
		in.MonitorsID = randomHex(8)
		if in.Remind == "" {
			in.Remind = alertScriptName
		}
	} else if cur, ok := a.db.Monitor(in.MonitorsID); ok {
		if in.RobotPass == "" {
			in.RobotPass = cur.RobotPass // password non modificata
		}
		in.Fail, in.PeersID = cur.Fail, cur.PeersID // gestiti solo da azioni/reset
	}
	in.Updated, in.Deleted = nowMs(), false
	if err := a.saveAndSync(Dump{Monitors: []Monitor{in}}); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]string{"monitors_id": in.MonitorsID})
}

func (a *App) uiDeleteMonitor(w http.ResponseWriter, r *http.Request) {
	m, ok := a.db.Monitor(r.PathValue("id"))
	if !ok {
		httpError(w, http.StatusNotFound, "monitor non trovato")
		return
	}
	m.Deleted, m.Updated, m.RobotPass = true, nowMs(), "" // tombstone, propagato ai peer
	if err := a.saveAndSync(Dump{Monitors: []Monitor{m}}); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// uiFailback: su conferma dalla UI, questo nodo riporta il failover IP sul master
// e, se riesce, azzera fail. L'esito arriva come evento (via websocket).
func (a *App) uiFailback(w http.ResponseWriter, r *http.Request) {
	m, ok := a.db.Monitor(r.PathValue("id"))
	if !ok || m.Deleted {
		httpError(w, http.StatusNotFound, "monitor non trovato")
		return
	}
	if !m.Fail {
		httpError(w, http.StatusBadRequest, "il monitor non è in fail")
		return
	}
	a.mu.Lock()
	st := a.state(m.MonitorsID)
	busy := st.acting
	st.acting = true
	a.mu.Unlock()
	if busy {
		httpError(w, http.StatusConflict, "azione già in corso su questo monitor")
		return
	}
	a.log.Printf("[%s] failback richiesto dalla UI", m.Name)
	go a.runFailback(m)
	writeJSON(w, map[string]string{"status": "failback avviato: l'esito comparirà negli eventi"})
}

func (a *App) uiPutPeer(w http.ResponseWriter, r *http.Request) {
	var in Peer
	if !decodeBody(w, r, &in) {
		return
	}
	in.PeersID = normMAC(in.PeersID)
	in.URL = strings.TrimRight(in.URL, "/")
	if len(in.PeersID) != 12 || in.URL == "" {
		httpError(w, http.StatusBadRequest, "peers_id (mac, 12 cifre hex) e url obbligatori")
		return
	}
	in.Updated, in.Deleted = nowMs(), false
	if err := a.saveAndSync(Dump{Peers: []Peer{in}}); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) uiDeletePeer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == a.selfID {
		httpError(w, http.StatusBadRequest, "non si può eliminare il nodo corrente")
		return
	}
	p, ok := a.db.Peer(id)
	if !ok {
		httpError(w, http.StatusNotFound, "peer non trovato")
		return
	}
	p.Deleted, p.Updated = true, nowMs()
	if err := a.saveAndSync(Dump{Peers: []Peer{p}}); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// uiJoin unisce questo nodo a un cluster esistente: pull del db dal nodo indicato,
// poi invio dell'intero db locale (che include il peer corrente) a tutti i peer.
func (a *App) uiJoin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL   string `json:"url"`
		Token string `json:"token"` // cluster_token del cluster a cui unirsi (se non già impostato)
	}
	if !decodeBody(w, r, &in) {
		return
	}
	in.URL = trimURL(in.URL)
	if in.Token = strings.TrimSpace(in.Token); in.Token != "" && in.Token != a.opt().ClusterToken {
		if len(in.Token) < 16 {
			httpError(w, http.StatusBadRequest, "token troppo corto")
			return
		}
		// updated=0 come i default: non prevale sul valore già presente nel cluster
		v, _ := json.Marshal(in.Token)
		if err := a.db.PutOpt(Opt{Name: "cluster_token", Value: v}); err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = a.loadOptions()
	}
	if err := a.pullFrom(in.URL); err != nil {
		httpError(w, http.StatusBadGateway, "join fallito: "+err.Error())
		return
	}
	if err := a.peerCall("POST", in.URL, "/api/v1/sync", a.db.Dump(), nil); err != nil {
		httpError(w, http.StatusBadGateway, "invio dati fallito: "+err.Error())
		return
	}
	a.broadcast(Dump{Peers: []Peer{a.self()}})
	a.hub.notify()
	writeJSON(w, map[string]bool{"ok": true})
}
