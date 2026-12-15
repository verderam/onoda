# onoda

Monitoraggio distribuito di servizi web. Più nodi (di norma 3) controllano gli stessi URL;
un'azione (di default lo switch di un Failover IP Hetzner) parte solo se il disservizio è
confermato dalla maggioranza dei nodi raggiungibili.

- Go, una sola dipendenza esterna: [bbolt](https://github.com/etcd-io/bbolt) (db `db/db.db`).
- Web UI integrata nel binario, aggiornamenti live via websocket (implementazione minima interna).
- Binario statico (`CGO_ENABLED=0`): gira identico su Alpine e Debian.

## Struttura in `/opt/onoda` (creata all'avvio se assente)

```
onoda           binario
onoda.json      configurazione (creata con i default al primo avvio)
db/db.db        database bbolt
actions/        script eseguibili per azioni e remind
logs/onoda.log  log
```

## Identità dei nodi

All'avvio il nodo legge la tabella `peers` e cerca un `peers_id` uguale al MAC (senza separatori,
minuscolo) di una delle sue NIC. Se non lo trova si registra con il MAC della NIC di uscita verso
internet. L'IPv4 di uscita è memorizzato nel peer (`egress_ip`) come informazione, non come id.

## Tabelle

| bucket     | chiave                         | contenuto |
|------------|--------------------------------|-----------|
| `peers`    | `peers_id`                     | url (endpoint API), name, egress_ip |
| `monitors` | `monitors_id`                  | url, failoverip, masterip, slaveip, fail, peers_id, action, credenziali Robot, remind |
| `downs`    | `monitors_id\|peers_id\|dt`    | down rilevati (dt in ms); la chiave rende univoca la terna |
| `events`   | `events_id`                    | esiti di switch e remind |

Replica: `peers` e `monitors` last-writer-wins sul campo `updated` (le cancellazioni sono
tombstone), `downs` ed `events` in sola aggiunta. Ogni modifica viene inviata subito ai peer
(`POST /api/v1/sync`) e ogni `sync_interval_s` ogni nodo scarica il db degli altri (`GET /api/v1/dump`).

## Logica di decisione

1. Un nodo dichiara il down di un URL dopo `down_after_s` di errori continuativi, se la sua rete è
   ok (risponde la maggioranza dei `web_probes`); scrive il down e lo invia ai peer.
2. Quorum: deve essere raggiungibile la maggioranza dei peer configurati (incluso sé stesso).
3. Conferma: il down deve essere riportato dalla maggioranza dei nodi raggiungibili.
4. Agisce il nodo con il `dt` più basso (a parità, `peers_id` minore), dopo essere risultato leader
   in due valutazioni consecutive. L'esito va in `events` e ai peer.
5. Switch riuscito: `fail=true`, `peers_id` = nodo che ha agito. Nessun altro switch finché `fail`
   non viene azzerato dalla UI. Ogni `remind_interval_s` quel nodo esegue `actions/<remind>`.

Lo switch Hetzner va solo da master a slave: se l'IP è già sullo slave non si torna indietro, così
un'eventuale doppia esecuzione è innocua. Prima dello switch si verifica che lo slave risponda.

Azioni: `hetzner` (default), `none`, `script:<nome>` (eseguibile in `actions/`, riceve le variabili
`ONODA_*`, vedi `actions/remind.sh.example`).

## Configurazione (`onoda.json`)

| campo | default | note |
|---|---|---|
| `listen` | `:65045` | |
| `public_url` | `http(s)://<ip uscita>:65045` | URL con cui gli altri nodi raggiungono questo |
| `cluster_token` | casuale | **identico su tutti i nodi**: autentica le API tra peer |
| `tls_cert`, `tls_key` | | consigliato: i dati replicati includono le credenziali Robot |
| `tls_skip_verify` | `false` | solo per certificati self-signed tra peer |
| `check_interval_s`, `timeout_s`, `down_after_s` | 10, 5, 60 | |
| `retry_after_s` | 900 | attesa prima di ritentare un'azione fallita |
| `remind_interval_s` | 3600 | |
| `sync_interval_s` | 60 | |
| `retention_days` | 30 | pulizia di downs/events |
| `web_probes` | google, cloudflare, microsoft | verifica della rete locale |
| `oauth` | | `client_id`, `client_secret`, `allowed_domain` e/o `allowed_emails`, `redirect_url` opzionale |

Accesso alla UI: con `oauth` configurato, login Google Workspace (il cookie vale su tutti i nodi);
altrimenti Basic auth `admin` / `cluster_token`. Ogni nodo va registrato come redirect URI
(`<public_url>/auth/callback`) nel client OAuth di Google Cloud.

## Compilazione e installazione

```sh
go mod tidy
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o onoda .
sudo sh install.sh      # Alpine (OpenRC) o Debian (systemd); compila da sé se trova Go
```

Avvio del cluster: installare su ogni nodo, copiare lo stesso `cluster_token` in tutti gli
`onoda.json`, riavviare, poi dalla UI di ogni nodo aggiuntivo usare **Join** con l'URL del primo.

Test di più nodi sulla stessa macchina: `onoda -dir /tmp/n1 -id aaaaaaaaaaa1` (l'opzione `-id`
forza il peers_id e serve solo per i test).

## API tra peer (Bearer `cluster_token`)

- `GET /api/v1/health` (senza autenticazione)
- `GET /api/v1/status` stato locale dei monitor
- `GET /api/v1/dump` intero db
- `POST /api/v1/sync` dati da fondere (peers, monitors, downs, events)
