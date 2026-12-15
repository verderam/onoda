// onoda - monitoraggio distribuito di servizi web con azioni su conferma di maggioranza.
// Un unico eseguibile: al primo avvio crea in -dir (default /opt/onoda) la struttura
// predefinita (cartelle, db con i parametri di default, script di alert); con -install si installa
// anche come servizio di sistema (OpenRC su Alpine, systemd su Debian).
package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const defaultDir = "/opt/onoda"

// version è impostata in compilazione: -ldflags "-X main.version=..."
var version = "dev"

type App struct {
	dir        string
	db         *Store
	log        *log.Logger
	transports [2]*http.Transport // client verso i peer: verifica TLS / tls_skip_verify

	selfID   string
	egressIP string // solo informativo
	sessKey  []byte

	running bool // servizio avviato (non esecuzione da riga di comando)
	optMu   sync.RWMutex
	options Options // parametri di cluster (tabella options)

	mu        sync.Mutex
	states    map[string]*MonState // stato locale per monitors_id
	peerViews map[string]*PeerView // ultima vista di ogni peer per peers_id
	hub       *Hub
}

func nowMs() int64 { return time.Now().UnixMilli() }

const scriptExample = `#!/bin/sh
# Esempio di script per onoda (azione "script:<nome>" o remind). Copiarlo e renderlo eseguibile.
# Argomenti: testo del messaggio (per remind e alert).
# Variabili: ONODA_KIND (switch|failback|remind|alert) ONODA_PEER ONODA_MONITOR_ID ONODA_MONITOR_NAME
#   ONODA_URL ONODA_FAILOVER_IP ONODA_MASTER_IP ONODA_SLAVE_IP ONODA_FAIL ONODA_SWITCHED_BY
logger -t onoda "$ONODA_KIND $ONODA_MONITOR_NAME: $*"
`

// setupLayout crea la struttura predefinita se assente.
func setupLayout(dir string) error {
	for _, d := range []string{dir, filepath.Join(dir, "db"), filepath.Join(dir, "actions"), filepath.Join(dir, "logs")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return fmt.Errorf("creazione cartella %s: %w", d, err)
		}
	}
	ex := filepath.Join(dir, "actions", "example.sh.txt")
	if !fileExists(ex) {
		return os.WriteFile(ex, []byte(scriptExample), 0o640)
	}
	return nil
}

// openApp prepara struttura, db (inizializzandolo se assente), identità e opzioni.
func openApp(dir, forceID string) (*App, error) {
	if err := setupLayout(dir); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(filepath.Join(dir, "logs", "onoda.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, fmt.Errorf("apertura log: %w", err)
	}
	logger := log.New(io.MultiWriter(os.Stderr, lf), "", log.LstdFlags|log.Lmsgprefix)

	dbPath := filepath.Join(dir, "db", "db.db")
	first := !fileExists(dbPath)
	db, err := openStore(dbPath)
	if err != nil {
		return nil, fmt.Errorf("database: %w (se il servizio è in esecuzione va fermato prima)", err)
	}
	app := &App{
		dir:       dir,
		db:        db,
		log:       logger,
		states:    map[string]*MonState{},
		peerViews: map[string]*PeerView{},
		transports: [2]*http.Transport{
			{TLSClientConfig: &tls.Config{}},
			{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		},
	}
	app.hub = newHub(app)
	if first {
		logger.Printf("db non trovato: inizializzato %s con i parametri di default", dbPath)
	}
	if err := app.seedOptions(); err != nil {
		return nil, fmt.Errorf("opzioni: %w", err)
	}
	if err := app.identify(forceID); err != nil {
		return nil, fmt.Errorf("identificazione nodo: %w", err)
	}
	if err := app.ensureUI(); err != nil {
		return nil, fmt.Errorf("credenziali UI: %w", err)
	}
	return app, nil
}

func main() {
	dir := flag.String("dir", defaultDir, "cartella base dell'applicazione")
	forceID := flag.String("id", "", "forza il peers_id (solo per test di più nodi sulla stessa macchina)")
	resetPass := flag.Bool("reset-ui-password", false, "genera nuove credenziali della web UI ed esce (a servizio fermo)")
	install := flag.Bool("install", false, "installa onoda come servizio (OpenRC/systemd) ed esce")
	publicURL := flag.String("url", "", "imposta l'URL API di questo nodo nella tabella peers, es. https://nodo1.example.com:65045")
	token := flag.String("token", "", "imposta il cluster_token comune a tutti i nodi")
	var setNode, setCommon []string
	flag.Func("set", "imposta un'opzione di questo nodo: nome=valore (ripetibile), poi esce", func(s string) error { setNode = append(setNode, s); return nil })
	flag.Func("set-common", "imposta un'opzione comune: nome=valore (ripetibile), poi esce", func(s string) error { setCommon = append(setCommon, s); return nil })
	showVersion := flag.Bool("version", false, "mostra la versione ed esce")
	flag.Parse()

	if *showVersion {
		fmt.Println("onoda", version)
		return
	}
	if *install {
		if err := runInstall(*dir, *publicURL, *token); err != nil {
			fmt.Fprintln(os.Stderr, "errore:", err)
			os.Exit(1)
		}
		return
	}

	app, err := openApp(*dir, *forceID)
	if err != nil {
		log.Fatal(err)
	}
	defer app.db.Close()
	if *resetPass {
		if err := resetUIPassword(app); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *publicURL != "" || *token != "" || len(setNode)+len(setCommon) > 0 {
		if err := app.applyCLI(*publicURL, *token, setNode, setCommon); err != nil {
			log.Fatal(err)
		}
		fmt.Println("impostazioni salvate nel db")
		return
	}
	app.running = true
	app.log.Printf("onoda %s: nodo %s avviato (ip uscita %s)", version, app.selfID, app.egressIP)

	go app.hub.run()
	go app.monitorLoop()
	go app.clusterLoop()
	go app.remindLoop()
	go app.pruneLoop()

	go func() { app.log.Fatalf("server API: %v", app.serveAPI()) }()
	app.log.Fatalf("server web UI: %v", app.serveUI())
}
