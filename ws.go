package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Implementazione minima (RFC 6455, solo server -> client in testo) per evitare dipendenze.
// La UI riceve lo stato completo a ogni cambiamento e comunque ogni 5 secondi.

type Hub struct {
	app     *App
	mu      sync.Mutex
	clients map[chan []byte]struct{}
	kick    chan struct{}
}

func newHub(a *App) *Hub {
	return &Hub{app: a, clients: map[chan []byte]struct{}{}, kick: make(chan struct{}, 1)}
}

func (h *Hub) notify() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}

func (h *Hub) run() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-h.kick:
			time.Sleep(200 * time.Millisecond) // raggruppa notifiche ravvicinate
		case <-t.C:
		}
		h.mu.Lock()
		n := len(h.clients)
		h.mu.Unlock()
		if n == 0 {
			continue
		}
		msg, err := json.Marshal(h.app.uiState())
		if err != nil {
			continue
		}
		h.mu.Lock()
		for c := range h.clients {
			select {
			case c <- msg:
			default: // client lento: salta questo aggiornamento
			}
		}
		h.mu.Unlock()
	}
}

func (h *Hub) serveWS(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		http.Error(w, "websocket richiesto", http.StatusBadRequest)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "Sec-WebSocket-Key mancante", http.StatusBadRequest)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack non supportato", http.StatusInternalServerError)
		return
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
		base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
	if err := brw.Flush(); err != nil {
		conn.Close()
		return
	}

	ch := make(chan []byte, 4)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { wsReadLoop(brw.Reader); close(done) }()
	defer func() {
		h.mu.Lock()
		delete(h.clients, ch)
		h.mu.Unlock()
		conn.Close()
	}()

	if msg, err := json.Marshal(h.app.uiState()); err == nil {
		ch <- msg
	}
	for {
		select {
		case <-done:
			return
		case msg := <-ch:
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if wsWriteText(conn, msg) != nil {
				return
			}
		}
	}
}

func wsWriteText(w io.Writer, p []byte) error {
	hdr := []byte{0x81} // FIN + testo
	switch n := len(p); {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(p)
	return err
}

// wsReadLoop scarta i frame del client e ritorna alla chiusura o a un errore.
func wsReadLoop(r *bufio.Reader) {
	var hdr [2]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return
		}
		if hdr[0]&0x0F == 0x8 { // close
			return
		}
		n := uint64(hdr[1] & 0x7F)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if hdr[1]&0x80 != 0 {
			n += 4 // mask key
		}
		if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
			return
		}
	}
}
