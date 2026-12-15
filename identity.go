package main

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
)

// normMAC: "AA:bb-cc.dd:ee:ff" -> "aabbccddeeff"
func normMAC(s string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(s) {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// localMACs ritorna i MAC delle NIC del sistema (normalizzati) -> nome interfaccia.
func localMACs() map[string]string {
	out := map[string]string{}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 || len(i.HardwareAddr) == 0 {
			continue
		}
		if m := normMAC(i.HardwareAddr.String()); m != "" && m != "000000000000" {
			out[m] = i.Name
		}
	}
	return out
}

// egressIPv4 ritorna l'IPv4 sorgente usato per uscire verso internet (nessun pacchetto inviato).
func egressIPv4() (net.IP, error) {
	c, err := net.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP, nil
}

// macOfIP ritorna il MAC dell'interfaccia che possiede l'IP dato.
func macOfIP(ip net.IP) string {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return normMAC(i.HardwareAddr.String())
			}
		}
	}
	return ""
}

// identify determina il peers_id del nodo cercando nella tabella peers un MAC
// presente sul sistema. Se non lo trova, registra il nodo con il MAC della NIC di uscita.
func (a *App) identify(forceID string) error {
	ip, err := egressIPv4()
	if err == nil {
		a.egressIP = ip.String()
	}
	macs := localMACs()
	if forceID != "" {
		macs = map[string]string{normMAC(forceID): "forced"}
	}
	if len(macs) == 0 {
		return errors.New("nessuna interfaccia di rete con MAC address")
	}

	var self *Peer
	for _, p := range a.db.Peers() {
		if _, ok := macs[p.PeersID]; ok {
			p := p
			self = &p
			break
		}
	}

	if self == nil {
		id := ""
		if forceID != "" {
			id = normMAC(forceID)
		} else if ip != nil {
			id = macOfIP(ip)
		}
		if _, ok := macs[id]; !ok {
			keys := make([]string, 0, len(macs))
			for k := range macs {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			id = keys[0]
		}
		self = &Peer{PeersID: id}
		a.log.Printf("nodo non presente nella tabella peers: registrato come %s", id)
	}
	a.selfID = self.PeersID

	url := a.cfg.PublicURL
	if url == "" {
		url = self.URL
	}
	if url == "" {
		_, port, _ := net.SplitHostPort(a.cfg.Listen)
		scheme := "http"
		if a.cfg.TLSCert != "" {
			scheme = "https"
		}
		url = fmt.Sprintf("%s://%s:%s", scheme, a.egressIP, port)
	}
	url = strings.TrimRight(url, "/")

	if self.URL != url || self.EgressIP != a.egressIP || self.Updated == 0 {
		self.URL, self.EgressIP, self.Updated = url, a.egressIP, nowMs()
		if self.Name == "" {
			self.Name = a.egressIP
		}
		return a.db.PutPeer(*self)
	}
	return nil
}

func (a *App) self() Peer {
	p, _ := a.db.Peer(a.selfID)
	return p
}
