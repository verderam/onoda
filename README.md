# onoda

Monitoraggio distribuito di servizi web. Più nodi (di norma 3) controllano gli stessi URL;
un'azione (di default lo switch di un Failover IP Hetzner) parte solo se il disservizio è
confermato dalla maggioranza dei nodi raggiungibili.

Un unico eseguibile Go (switch Hetzner, web UI, installazione del servizio inclusi), con una sola
dipendenza esterna ([bbolt](https://github.com/etcd-io/bbolt)). Binario statico: identico su Alpine e Debian.

Esiste anche una versione da riga di comando in bash, con configurazione su file di testo
condivisa tramite etcd: vedi [`sh/`](sh/README.md).

## Binari precompilati

GitHub Actions compila a ogni push binari statici `linux/amd64` e `linux/arm64` (tab **Actions** →
ultimo run → artifact `onoda`). Con un tag `v*` (es. `git tag v0.1.0 && git push --tags`) crea una
release con i binari allegati.

## Installazione

```sh
go mod tidy
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o onoda .

# primo nodo: cluster_token casuale generato al primo avvio e stampato
sudo ./onoda -install -url https://nodo1.example.com:65045
# altri nodi, con lo stesso token
sudo ./onoda -install -url https://nodo2.example.com:65045 -token <cluster_token>
```

`-install` ferma il servizio se già presente, copia l'eseguibile in `/opt/onoda`, inizializza il db
se assente, applica `-url`/`-token`, scrive il servizio (OpenRC su Alpine, systemd su Debian) e
logrotate, installa `curl` se manca (serve allo script di alert), abilita il servizio al boot e lo
avvia. Poi, dalla UI di ogni nodo aggiuntivo: **Join** con l'URL API del primo nodo.

Non esiste alcun file di configurazione. A ogni avvio onoda legge `/opt/onoda/db/db.db`; se non
esiste lo inizializza con i parametri di default (token casuale compreso), inserisce se stesso nella
tabella `peers` e poi lo legge. Struttura creata se assente:

```
/opt/onoda/onoda                   eseguibile
/opt/onoda/ui-credentials.txt      credenziali web UI generate (da eliminare dopo averle annotate)
/opt/onoda/db/db.db                database bbolt
/opt/onoda/actions/alert.sh        script di alert Telegram (generato dalla UI)
/opt/onoda/actions/example.sh.txt  esempio di script personalizzato
/opt/onoda/logs/onoda.log
```

## Porte

| porta | default | uso |
|---|---|---|
| API peer | `:65045` (`api_listen`) | comunicazione tra nodi, da esporre agli altri peer |
| web UI | `127.0.0.1:65046` (`ui_listen`) | solo locale: `ssh -L 65046:127.0.0.1:65046 nodo` |

## Configurazione

Tutti i parametri stanno nella tabella `options` del db, modificabili dalla UI o da riga di comando:

- record **senza** `peers_id`: valore comune a tutti i nodi;
- record **con** `peers_id`: valore specifico di quel nodo, che prevale su quello comune.

| opzione | default | note |
|---|---|---|
| `api_listen` | `:65045` | richiede riavvio |
| `ui_listen` | `127.0.0.1:65046` | richiede riavvio |
| `tls_cert`, `tls_key` | | TLS delle API tra peer, richiede riavvio |
| `tls_skip_verify` | `false` | solo per certificati self-signed tra peer |
| `cluster_token` | casuale | identico su tutti i nodi; si imposta con Join o `-token` |
| `check_interval_s`, `timeout_s`, `down_after_s` | 10, 5, 60 | |
| `retry_after_s` | 900 | attesa prima di ritentare un'azione fallita |
| `remind_interval_s` | 3600 | |
| `sync_interval_s` | 60 | |
| `retention_days` | 30 | |
| `web_probes` | google, cloudflare, microsoft | verifica della rete locale |
| `robot_url` | `https://robot-ws.your-server.de` | |
| `telegram_cid`, `telegram_token` | | alert |
| `oauth_*` | | login Google Workspace opzionale |

L'URL API di ogni nodo è il campo `url` della tabella `peers` (al primo avvio
`http://<ip uscita>:<porta api>`, da correggere dalla UI o con `-url`).

**Ogni salvataggio invia l'intera configurazione (opzioni, peer, monitor) a tutti i peer**, che la
salvano nel proprio db; la UI mostra l'esito per ogni peer.

Da riga di comando (a servizio fermo, il db è in uso esclusivo):

```sh
onoda -set api_listen=10.0.0.1:65045      # opzione di questo nodo
onoda -set-common down_after_s=90         # opzione comune
onoda -url https://nodo1.example.com:65045 -token <cluster_token>
```

## Sincronizzazione del db

- Ogni modifica (configurazione, down, eventi) viene inviata subito ai peer (`POST /api/v1/sync`).
- Ogni `sync_interval_s` ogni nodo scarica il db degli altri e lo fonde (`GET /api/v1/dump`).
- Il pulsante **Sync ora** invia l'intero db a tutti i peer e lo riscarica da ciascuno.

Fusione: `options`, `peers`, `monitors` last-writer-wins sul campo `updated` (cancellazioni come
tombstone); `downs` ed `events` in sola aggiunta. Il bucket `settings` (credenziali UI, chiave di
sessione) è locale e non viene replicato.

## Tabelle

| bucket | chiave | contenuto |
|---|---|---|
| `options` | `peers_id\|nome` | parametri (peers_id vuoto = comune) |
| `peers` | `peers_id` (MAC senza separatori) | url (endpoint API), name |
| `monitors` | `monitors_id` | url, failoverip, masterip, slaveip, fail, peers_id, action, credenziali Robot, remind |
| `downs` | `monitors_id\|peers_id\|dt` | down rilevati (dt in ms) |
| `events` | `events_id` | esiti di switch, failback, remind |
| `settings` | chiave | locale: credenziali UI (hash PBKDF2), chiave di sessione |

## Identità dei nodi

Il MAC address serve solo a identificare il nodo: all'avvio onoda cerca nella tabella `peers` un
`peers_id` uguale al MAC di una delle sue NIC. Se non lo trova si registra con il MAC della NIC di
uscita e un URL di default. L'IP del nodo non viene memorizzato.

## Logica di decisione

1. Un nodo dichiara il down dopo `down_after_s` di errori continuativi, se la sua rete è ok
   (risponde la maggioranza dei `web_probes`); scrive il down e lo invia ai peer.
2. Quorum: deve essere raggiungibile la maggioranza dei peer configurati (incluso sé stesso).
3. Conferma: il down deve essere riportato dalla maggioranza dei nodi raggiungibili.
4. Agisce il nodo con il `dt` più basso (a parità, `peers_id` minore), dopo essere risultato leader
   in due valutazioni consecutive.
5. Switch riuscito: `fail=true`, `peers_id` = nodo che ha agito, alert Telegram. Finché `fail` è
   true non si fanno altri switch e ogni `remind_interval_s` quel nodo esegue lo script di remind
   (default `alert.sh`).

Lo switch va solo da master a slave (il failback solo da slave a master): se l'IP è già nella
posizione voluta non si fa nulla, così una doppia esecuzione è innocua. Prima di ogni switch si
verifica che il server di destinazione risponda.

**Failback**: il pulsante nella UI, previa conferma, fa eseguire al nodo corrente lo switch del
failover IP sul master; se riesce azzera `fail` e invia l'alert.

## Alert Telegram

Dalla UI (Opzioni) si impostano chat id e token del bot: ogni nodo rigenera
`actions/alert.sh`, che invia il testo ricevuto come argomento. Il pulsante **Invia test Telegram**
lo prova dal nodo corrente. L'alert viene inviato a ogni failover, failback (riuscito o no) e remind.

## Azioni

`hetzner` (default), `none`, `script:<nome>`: eseguibile in `actions/`, riceve le variabili
`ONODA_*` (vedi `actions/example.sh.txt`) con `ONODA_KIND` = `switch` o `failback`.

## Accesso alla web UI

Utente e password generati al primo avvio (hash nel db, in chiaro solo in `ui-credentials.txt`).
Per rigenerarli, a servizio fermo: `onoda -reset-ui-password`. Con `oauth` configurato si usa il
login Google Workspace (redirect URI di default `http://localhost:65046/auth/callback`).

## API tra peer (Bearer `cluster_token`)

- `GET /api/v1/health` (senza autenticazione)
- `GET /api/v1/status` stato locale dei monitor
- `GET /api/v1/dump` intero db replicabile
- `POST /api/v1/sync` dati da fondere

Senza `tls_cert`/`tls_key` token, credenziali Robot e token Telegram viaggiano in chiaro.

## Test locale di più nodi

`onoda -dir /tmp/n1 -id aaaaaaaaaaa1` (`-id` forza il peers_id, solo per test).
