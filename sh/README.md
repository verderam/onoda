# onoda.sh

Versione da riga di comando di onoda: un solo script bash, dipendenze **bash ≥ 5, curl, jq**.
Configurazione in un file di testo, condivisa e coordinata tramite **etcd** (API v3 JSON via curl,
senza `etcdctl`).

## Perché etcd

etcd non serve solo a distribuire la configurazione: è un archivio con consenso (Raft), quindi
risolve anche il coordinamento tra i nodi.

- **Lock atomico**: lo switch parte solo se il nodo riesce a creare la chiave `/onoda/mon/<nome>/fail`
  con una transazione "crea se non esiste". Anche con viste diverse, agisce un solo nodo.
- **Presenza tramite lease**: battito e voti di ogni nodo sono legati a un lease con TTL. Se un nodo
  muore o si isola, i suoi dati spariscono da soli.
- **Quorum reale**: con etcd sugli stessi 3 nodi, un nodo isolato dalla maggioranza non riesce né a
  leggere né a scrivere, quindi non può agire.

## Chiavi su etcd

| chiave | contenuto |
|---|---|
| `/onoda/config` | file di configurazione condiviso |
| `/onoda/nodes/<id>` | battito del nodo (lease) |
| `/onoda/mon/<nome>/down/<id>` | voto di down del nodo, valore = istante in ms (lease) |
| `/onoda/mon/<nome>/fail` | `<id nodo> <ms> <esito>`: switch eseguito, nessun altro switch finché esiste |
| `/onoda/mon/<nome>/hold` | blocco dopo un tentativo fallito (lease di `RETRY_AFTER` secondi) |

## Logica

1. Ogni nodo controlla gli URL ogni `CHECK_INTERVAL` secondi.
2. Dopo `DOWN_AFTER` secondi di errori, se la rete locale è ok (maggioranza dei `WEB_PROBES`;
   altrimenti diagnostica con `PING_PROBES` e gateway, ed `ERRORE RETE` nel log), il nodo scrive il
   suo voto su etcd.
3. Si agisce solo se i nodi attivi sono la maggioranza di `NODES` e i voti la maggioranza dei nodi
   attivi.
4. Tenta il nodo con il voto più vecchio (a parità, id minore), protetto dal lock atomico.
5. Switch riuscito: chiave `fail`, alert Telegram, hook in `/etc/onoda/hooks.d/`; poi ogni
   `REMIND_INTERVAL` il nodo che ha commutato invia un promemoria.
6. Switch fallito: chiave `hold` per `RETRY_AFTER` secondi, alert, poi nuovo tentativo.

Lo switch va solo da master a slave (il failback solo da slave a master) e verifica prima che la
destinazione risponda.

## File

| file | contenuto |
|---|---|
| `/etc/onoda/node.conf` | **locale**: `ETCD_ENDPOINTS`, credenziali/certificati etcd, `NODE_ID` opzionale (default: MAC dell'interfaccia della route di default) |
| `/etc/onoda/onoda.conf` | copia locale della configurazione condivisa, aggiornata da etcd |
| `/etc/onoda/hooks.d/*` | eseguibili lanciati dopo switch e failback (variabili `ONODA_*`) |
| `/var/log/onoda.log` | log |

La configurazione condivisa non viene mai eseguita come script (arriva da etcd): è letta riga per riga.

```sh
NODES=3                 # nodi previsti: quorum = maggioranza
CHECK_INTERVAL=10
TIMEOUT=5
DOWN_AFTER=60
RETRY_AFTER=900
REMIND_INTERVAL=3600
WEB_PROBES=https://www.google.com https://www.cloudflare.com https://www.microsoft.com
PING_PROBES=1.1.1.1 8.8.8.8 9.9.9.9
ROBOT_URL=https://robot-ws.your-server.de
ROBOT_USER=#ws+XXXXXXXX
ROBOT_PASS="password"
TELEGRAM_CID=-100123456789
TELEGRAM_TKN=123456:ABC...
# monitor <nome> <url> <failover_ip> <master_ip> <slave_ip>
monitor web https://www.example.com/health 203.0.113.60 198.51.100.10 198.51.100.20
```

## Comandi

```sh
onoda.sh install                  # dipendenze, /usr/local/bin, node.conf, servizio OpenRC/systemd
onoda.sh config push onoda.conf   # valida e pubblica: i nodi la applicano entro un ciclo
onoda.sh config edit              # modifica con $EDITOR, valida e pubblica
onoda.sh config show | pull
onoda.sh status                   # nodi attivi, check locale, voti, fail
onoda.sh failback web             # da questo nodo: IP sul master (se risponde), rimuove il fail
onoda.sh reset web                # rimuove il fail senza toccare l'IP
onoda.sh alert "testo"            # messaggio Telegram di prova
```

`failback` e `reset` chiedono conferma (`-y` per saltarla).

## etcd

Cluster di 3 membri, uno su ogni nodo di monitoraggio. Pacchetti: Alpine `etcd` (repository
community), Debian `etcd-server`, oppure i binari ufficiali da GitHub. Esempio per il nodo 1:

```sh
etcd --name n1 --data-dir /var/lib/etcd \
  --listen-peer-urls http://10.0.0.1:2380 --initial-advertise-peer-urls http://10.0.0.1:2380 \
  --listen-client-urls http://10.0.0.1:2379,http://127.0.0.1:2379 --advertise-client-urls http://10.0.0.1:2379 \
  --initial-cluster n1=http://10.0.0.1:2380,n2=http://10.0.0.2:2380,n3=http://10.0.0.3:2380 \
  --initial-cluster-state new --initial-cluster-token onoda
```

**Sicurezza**: etcd contiene password Robot e token Telegram. Va esposto solo sulla rete privata
tra i nodi, con TLS (`ETCD_CACERT`, `ETCD_CERT`, `ETCD_KEY` in `node.conf`) e/o autenticazione
(`etcdctl user add onoda`, `etcdctl auth enable`; poi `ETCD_USER`/`ETCD_PASS`).
