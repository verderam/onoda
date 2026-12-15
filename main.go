// onoda - monitoraggio distribuito di servizi web con azioni su conferma di maggioranza.
// Un unico eseguibile: al primo avvio crea in -dir (default /opt/onoda) la struttura
// predefinita (cartelle, configurazione, db, script di alert); con -install si installa
// anche come servizio di sistema (OpenRC su Alpine, systemd su Debian).
package main

import (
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

type App struct {
	dir    string
	cfg    *Config
	db     *Store
	log    *log.Logger
	client *http.Client // client verso i peer

	selfID   string
	egressIP string // solo informativo
	sessKey  []byte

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

func main() {
	dir := flag.String("dir", defaultDir, "cartella base dell'applicazione")
	forceID := flag.String("id", "", "forza il peers_id (solo per test di più nodi sulla stessa macchina)")
	resetPass := flag.Bool("reset-ui-password", false, "genera nuove credenziali della web UI ed esce (a servizio fermo)")
	install := flag.Bool("install", false, "installa onoda come servizio (OpenRC/systemd) ed esce")
	publicURL := flag.String("public-url", "", "con -install: URL API di questo nodo, es. https://nodo1.example.com:65045")
	token := flag.String("token", "", "con -install: cluster_token comune a tutti i nodi")
	flag.Parse()

	if *install {
		if err := runInstall(*dir, *publicURL, *token); err != nil {
			fmt.Fprintln(os.Stderr, "errore:", err)
			os.Exit(1)
		}
		return
	}

	if err := setupLayout(*dir); err != nil {
		log.Fatal(err)
	}
	lf, err := os.OpenFile(filepath.Join(*dir, "logs", "onoda.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		log.Fatalf("apertura log: %v", err)
	}
	logger := log.New(io.MultiWriter(os.Stderr, lf), "", log.LstdFlags|log.Lmsgprefix)

	cfg, created, err := loadConfig(filepath.Join(*dir, "onoda.json"))
	if err != nil {
		logger.Fatalf("configurazione: %v", err)
	}
	if created {
		logger.Printf("creata configurazione di default in %s (copiare lo stesso cluster_token su tutti i nodi)", filepath.Join(*dir, "onoda.json"))
	}

	db, err := openStore(filepath.Join(*dir, "db", "db.db"))
	if err != nil {
		logger.Fatalf("database: %v (se il servizio è in esecuzione va fermato prima)", err)
	}
	defer db.Close()

	app := &App{
		dir:       *dir,
		cfg:       cfg,
		db:        db,
		log:       logger,
		client:    newPeerClient(cfg),
		states:    map[string]*MonState{},
		peerViews: map[string]*PeerView{},
	}
	app.hub = newHub(app)

	if *resetPass {
		if err := resetUIPassword(app); err != nil {
			logger.Fatal(err)
		}
		return
	}
	if err := app.loadOptions(); err != nil {
		logger.Fatalf("opzioni: %v", err)
	}
	if err := app.ensureUI(); err != nil {
		logger.Fatalf("credenziali UI: %v", err)
	}
	if err := app.identify(*forceID); err != nil {
		logger.Fatalf("identificazione nodo: %v", err)
	}
	logger.Printf("nodo %s avviato (ip uscita %s)", app.selfID, app.egressIP)

	go app.hub.run()
	go app.monitorLoop()
	go app.clusterLoop()
	go app.remindLoop()
	go app.pruneLoop()

	go func() { logger.Fatalf("server API: %v", app.serveAPI()) }()
	logger.Fatalf("server web UI: %v", app.serveUI())
}
