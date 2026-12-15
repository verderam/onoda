package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Bucket = "tabelle". Il contenuto converge su tutti i nodi:
// peers e monitors con last-writer-wins su Updated, downs ed events in sola aggiunta.
var (
	bPeers    = []byte("peers")
	bMonitors = []byte("monitors")
	bDowns    = []byte("downs")
	bEvents   = []byte("events")
	bOptions  = []byte("options")  // parametri: comuni (peers_id vuoto) o del singolo nodo; replicati
	bSettings = []byte("settings") // locale, non replicato (credenziali UI, chiave di sessione)
)

type Peer struct {
	PeersID string `json:"peers_id"` // mac address senza separatori, minuscolo
	URL     string `json:"url"`      // endpoint API, es. https://nodo1.example.com:65045
	Name    string `json:"name"`
	Updated int64  `json:"updated"`
	Deleted bool   `json:"deleted,omitempty"`
}

type Monitor struct {
	MonitorsID string `json:"monitors_id"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	FailoverIP string `json:"failoverip"`
	MasterIP   string `json:"masterip"`
	SlaveIP    string `json:"slaveip"`
	Fail       bool   `json:"fail"`     // true: switch già effettuato, niente più azioni, solo remind
	PeersID    string `json:"peers_id"` // peer che ha effettuato la commutazione
	Action     string `json:"action"`   // "hetzner" (default), "script:<nome>", "none"
	RobotUser  string `json:"robot_user"`
	RobotPass  string `json:"robot_pass,omitempty"`
	Remind     string `json:"remind"` // nome dello script in actions/
	Updated    int64  `json:"updated"`
	Deleted    bool   `json:"deleted,omitempty"`
}

type Down struct {
	DownsID    string `json:"downs_id"` // = monitors_id|peers_id|dt: univoco su tutti i campi
	MonitorsID string `json:"monitors_id"`
	PeersID    string `json:"peers_id"`
	Dt         int64  `json:"dt"` // ms
}

type Event struct {
	EventsID   string `json:"events_id"`
	MonitorsID string `json:"monitors_id"`
	PeersID    string `json:"peers_id"`
	Dt         int64  `json:"dt"`
	Kind       string `json:"kind"` // switch | remind
	OK         bool   `json:"ok"`
	Message    string `json:"message"`
}

type Dump struct {
	Options  []Opt     `json:"options,omitempty"`
	Peers    []Peer    `json:"peers,omitempty"`
	Monitors []Monitor `json:"monitors,omitempty"`
	Downs    []Down    `json:"downs,omitempty"`
	Events   []Event   `json:"events,omitempty"`
}

func (d Dump) empty() bool {
	return len(d.Options) == 0 && len(d.Peers)+len(d.Monitors)+len(d.Downs)+len(d.Events) == 0
}

func downKey(monitorsID, peersID string, dt int64) string {
	return fmt.Sprintf("%s|%s|%013d", monitorsID, peersID, dt)
}

type Store struct{ db *bolt.DB }

func openStore(path string) (*Store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bPeers, bMonitors, bDowns, bEvents, bOptions, bSettings} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	return &Store{db}, err
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Setting(k string) string {
	var v string
	_ = s.db.View(func(tx *bolt.Tx) error {
		v = string(tx.Bucket(bSettings).Get([]byte(k)))
		return nil
	})
	return v
}

func (s *Store) PutSettings(kv map[string]string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		for k, v := range kv {
			if err := tx.Bucket(bSettings).Put([]byte(k), []byte(v)); err != nil {
				return err
			}
		}
		return nil
	})
}

func putJSON(tx *bolt.Tx, bucket []byte, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Bucket(bucket).Put([]byte(key), data)
}

func listAll[T any](s *Store, bucket []byte) []T {
	var out []T
	_ = s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucket).ForEach(func(_, v []byte) error {
			var item T
			if json.Unmarshal(v, &item) == nil {
				out = append(out, item)
			}
			return nil
		})
	})
	return out
}

func getOne[T any](s *Store, bucket []byte, key string) (T, bool) {
	var item T
	found := false
	_ = s.db.View(func(tx *bolt.Tx) error {
		if v := tx.Bucket(bucket).Get([]byte(key)); v != nil {
			found = json.Unmarshal(v, &item) == nil
		}
		return nil
	})
	return item, found
}

func (s *Store) AllPeers() []Peer { return listAll[Peer](s, bPeers) }

func (s *Store) Peers() []Peer {
	var out []Peer
	for _, p := range s.AllPeers() {
		if !p.Deleted {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PeersID < out[j].PeersID })
	return out
}

func (s *Store) Monitors() []Monitor {
	var out []Monitor
	for _, m := range listAll[Monitor](s, bMonitors) {
		if !m.Deleted {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Store) Opts() []Opt { return listAll[Opt](s, bOptions) }

func (s *Store) PutOpt(o Opt) error {
	return s.db.Update(func(tx *bolt.Tx) error { return putJSON(tx, bOptions, o.key(), o) })
}

// SeedOpts inserisce i record assenti (non sovrascrive quelli esistenti).
func (s *Store) SeedOpts(opts []Opt) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		for _, o := range opts {
			if tx.Bucket(bOptions).Get([]byte(o.key())) == nil {
				if err := putJSON(tx, bOptions, o.key(), o); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Store) Monitor(id string) (Monitor, bool) { return getOne[Monitor](s, bMonitors, id) }
func (s *Store) Peer(id string) (Peer, bool)       { return getOne[Peer](s, bPeers, id) }

func (s *Store) PutPeer(p Peer) error {
	return s.db.Update(func(tx *bolt.Tx) error { return putJSON(tx, bPeers, p.PeersID, p) })
}

func (s *Store) PutMonitor(m Monitor) error {
	return s.db.Update(func(tx *bolt.Tx) error { return putJSON(tx, bMonitors, m.MonitorsID, m) })
}

// Merge applica i dati ricevuti da un peer; ritorna true se qualcosa è cambiato.
func (s *Store) Merge(d Dump) (bool, error) {
	changed := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		newer := func(bucket []byte, key string, updated int64) bool {
			v := tx.Bucket(bucket).Get([]byte(key))
			if v == nil {
				return true
			}
			var cur struct {
				Updated int64 `json:"updated"`
			}
			return json.Unmarshal(v, &cur) != nil || updated > cur.Updated
		}
		missing := func(bucket []byte, key string) bool { return tx.Bucket(bucket).Get([]byte(key)) == nil }

		for _, o := range d.Options {
			if o.Name != "" && newer(bOptions, o.key(), o.Updated) {
				if err := putJSON(tx, bOptions, o.key(), o); err != nil {
					return err
				}
				changed = true
			}
		}
		for _, p := range d.Peers {
			if p.PeersID != "" && newer(bPeers, p.PeersID, p.Updated) {
				if err := putJSON(tx, bPeers, p.PeersID, p); err != nil {
					return err
				}
				changed = true
			}
		}
		for _, m := range d.Monitors {
			if m.MonitorsID != "" && newer(bMonitors, m.MonitorsID, m.Updated) {
				if err := putJSON(tx, bMonitors, m.MonitorsID, m); err != nil {
					return err
				}
				changed = true
			}
		}
		for _, dn := range d.Downs {
			dn.DownsID = downKey(dn.MonitorsID, dn.PeersID, dn.Dt)
			if missing(bDowns, dn.DownsID) {
				if err := putJSON(tx, bDowns, dn.DownsID, dn); err != nil {
					return err
				}
				changed = true
			}
		}
		for _, e := range d.Events {
			if e.EventsID != "" && missing(bEvents, e.EventsID) {
				if err := putJSON(tx, bEvents, e.EventsID, e); err != nil {
					return err
				}
				changed = true
			}
		}
		return nil
	})
	return changed, err
}

func (s *Store) Dump() Dump {
	return Dump{
		Options:  s.Opts(),
		Peers:    s.AllPeers(),
		Monitors: listAll[Monitor](s, bMonitors),
		Downs:    listAll[Down](s, bDowns),
		Events:   listAll[Event](s, bEvents),
	}
}

func (s *Store) RecentDowns(n int) []Down {
	all := listAll[Down](s, bDowns)
	sort.Slice(all, func(i, j int) bool { return all[i].Dt > all[j].Dt })
	if len(all) > n {
		all = all[:n]
	}
	return all
}

func (s *Store) RecentEvents(n int) []Event {
	all := listAll[Event](s, bEvents)
	sort.Slice(all, func(i, j int) bool { return all[i].Dt > all[j].Dt })
	if len(all) > n {
		all = all[:n]
	}
	return all
}

// Prune elimina downs ed events più vecchi di before (ms).
func (s *Store) Prune(before int64) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bDowns, bEvents} {
			bk := tx.Bucket(b)
			var del [][]byte
			_ = bk.ForEach(func(k, v []byte) error {
				var x struct {
					Dt int64 `json:"dt"`
				}
				if json.Unmarshal(v, &x) == nil && x.Dt < before {
					del = append(del, append([]byte(nil), k...))
				}
				return nil
			})
			for _, k := range del {
				if err := bk.Delete(k); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
