#!/usr/bin/env bash
# onoda.sh - monitoraggio distribuito di servizi web con failover IP Hetzner.
# Versione da riga di comando di onoda. Dipendenze: bash >= 5, curl, jq.
# Coordinamento e configurazione condivisa tramite etcd (API v3 JSON, via curl).
#
#   onoda.sh run                      demone (da avviare come servizio)
#   onoda.sh status                   stato di nodi, monitor, voti, fail
#   onoda.sh config push [file]       pubblica la configurazione condivisa su etcd
#   onoda.sh config pull              scarica la configurazione condivisa in locale
#   onoda.sh config show              mostra la configurazione condivisa su etcd
#   onoda.sh config edit              modifica con $EDITOR e pubblica
#   onoda.sh failback <monitor> [-y]  riporta il failover IP sul master e rimuove il fail
#   onoda.sh reset <monitor> [-y]     rimuove il fail senza toccare l'IP
#   onoda.sh alert <testo>            invia un messaggio Telegram
#   onoda.sh install                  installa come servizio (OpenRC o systemd)
set -uo pipefail

ONODA_DIR=${ONODA_DIR:-/etc/onoda}
NODE_CONF=$ONODA_DIR/node.conf        # locale: endpoint etcd, credenziali etcd, id nodo
SHARED_CONF=$ONODA_DIR/onoda.conf     # copia locale della configurazione condivisa
HOOK_DIR=$ONODA_DIR/hooks.d           # eseguibili lanciati dopo switch/failback
LOG_FILE=${LOG_FILE:-/var/log/onoda.log}
PFX=/onoda                            # prefisso delle chiavi su etcd

# ---------------------------------------------------------------------------
# utilità
# ---------------------------------------------------------------------------
log() {
    local line
    printf -v line '%(%F %T)T %s' -1 "$*"
    printf '%s\n' "$line" >>"$LOG_FILE" 2>/dev/null || printf '%s\n' "$line" >&2
    [[ -t 2 ]] && printf '%s\n' "$line" >&2
    return 0
}
die() { echo "errore: $*" >&2; exit 1; }
now_ms() { local t=${EPOCHREALTIME/[.,]/}; echo "${t:0:13}"; }
now_s() { echo "${EPOCHREALTIME%%[.,]*}"; }
b64() { jq -rn --arg s "$1" '$s|@base64'; }
confirm() { [[ ${YES:-0} == 1 ]] && return 0; read -r -p "$1 [s/N] " r; [[ $r == [sSyY]* ]]; }

# id del nodo: MAC (senza separatori) dell'interfaccia della route di default
default_iface() { awk '$2 == "00000000" && $3 != "00000000" { print $1; exit }' /proc/net/route 2>/dev/null; }
default_gw() {
    local hex
    hex=$(awk '$2 == "00000000" && $3 != "00000000" { print $3; exit }' /proc/net/route 2>/dev/null) || return 1
    [[ -n $hex ]] || return 1
    printf '%d.%d.%d.%d' "0x${hex:6:2}" "0x${hex:4:2}" "0x${hex:2:2}" "0x${hex:0:2}"
}
detect_node_id() {
    local ifc mac
    ifc=$(default_iface)
    [[ -n $ifc && -r /sys/class/net/$ifc/address ]] && mac=$(</sys/class/net/$ifc/address)
    mac=${mac//:/}
    [[ -n $mac && $mac != 000000000000 ]] && echo "$mac"
}

# ---------------------------------------------------------------------------
# configurazione
# ---------------------------------------------------------------------------
# node.conf (locale, letto con source): ETCD_ENDPOINTS, ETCD_USER, ETCD_PASS,
# ETCD_CACERT, ETCD_CERT, ETCD_KEY, NODE_ID (opzionale)
load_node_conf() {
    [[ -r $NODE_CONF ]] || die "manca $NODE_CONF (eseguire: onoda.sh install)"
    # shellcheck disable=SC1090
    . "$NODE_CONF"
    : "${ETCD_ENDPOINTS:?ETCD_ENDPOINTS mancante in $NODE_CONF}"
    ETCD_TIMEOUT=${ETCD_TIMEOUT:-5}
    NODE_ID=${NODE_ID:-$(detect_node_id)}
    [[ -n $NODE_ID ]] || die "impossibile determinare NODE_ID: impostarlo in $NODE_CONF"
    CURL_TLS=()
    [[ -n ${ETCD_CACERT:-} ]] && CURL_TLS+=(--cacert "$ETCD_CACERT")
    [[ -n ${ETCD_CERT:-} ]] && CURL_TLS+=(--cert "$ETCD_CERT")
    [[ -n ${ETCD_KEY:-} ]] && CURL_TLS+=(--key "$ETCD_KEY")
    ETCD_TOKEN=""
}

# Configurazione condivisa: NON viene eseguita (arriva da etcd), solo letta riga per riga.
#   CHIAVE=valore
#   monitor <nome> <url> <failover_ip> <master_ip> <slave_ip>
CONF_KEYS=" NODES CHECK_INTERVAL TIMEOUT DOWN_AFTER RETRY_AFTER REMIND_INTERVAL WEB_PROBES PING_PROBES ROBOT_URL ROBOT_USER ROBOT_PASS TELEGRAM_CID TELEGRAM_TKN "
parse_shared_conf() { # $1 file; imposta le variabili globali; ritorna !=0 se non valido
    local file=$1 line key val n=0 err=0 name url fip mip sip extra
    NODES=3 CHECK_INTERVAL=10 TIMEOUT=5 DOWN_AFTER=60 RETRY_AFTER=900 REMIND_INTERVAL=3600
    WEB_PROBES="https://www.google.com https://www.cloudflare.com https://www.microsoft.com"
    PING_PROBES="1.1.1.1 8.8.8.8 9.9.9.9" ROBOT_URL=https://robot-ws.your-server.de
    ROBOT_USER="" ROBOT_PASS="" TELEGRAM_CID="" TELEGRAM_TKN=""
    MONITORS=(); declare -gA M_URL=() M_FIP=() M_MIP=() M_SIP=()
    while IFS= read -r line || [[ -n $line ]]; do
        n=$((n + 1))
        line=${line%$'\r'}
        [[ $line =~ ^[[:space:]]*(#|$) ]] && continue
        if [[ $line =~ ^[[:space:]]*monitor[[:space:]] ]]; then
            read -r _ name url fip mip sip extra <<<"$line"
            if [[ ! $name =~ ^[A-Za-z0-9_.-]+$ || ! $url =~ ^https?:// || -z $sip || -n $extra ]]; then
                echo "riga $n: monitor non valido: $line" >&2; err=1; continue
            fi
            MONITORS+=("$name"); M_URL[$name]=$url; M_FIP[$name]=$fip; M_MIP[$name]=$mip; M_SIP[$name]=$sip
        elif [[ $line =~ ^[[:space:]]*([A-Z_]+)=(.*)$ ]]; then
            key=${BASH_REMATCH[1]} val=${BASH_REMATCH[2]}
            val=${val%"${val##*[![:space:]]}"}               # trim a destra
            [[ $val =~ ^\"(.*)\"$ ]] && val=${BASH_REMATCH[1]} # virgolette facoltative
            if [[ $CONF_KEYS != *" $key "* ]]; then echo "riga $n: chiave sconosciuta $key" >&2; err=1; continue; fi
            printf -v "$key" '%s' "$val"
        else
            echo "riga $n: non riconosciuta: $line" >&2; err=1
        fi
    done <"$file"
    for key in NODES CHECK_INTERVAL TIMEOUT DOWN_AFTER RETRY_AFTER REMIND_INTERVAL; do
        [[ ${!key} =~ ^[0-9]+$ ]] || { echo "$key deve essere un numero" >&2; err=1; }
    done
    [[ -z $TELEGRAM_CID || $TELEGRAM_CID =~ ^(-?[0-9]+|@[A-Za-z0-9_]+)$ ]] || { echo "TELEGRAM_CID non valido" >&2; err=1; }
    return $err
}

# ---------------------------------------------------------------------------
# etcd (API v3 JSON gateway)
# ---------------------------------------------------------------------------
etcd_auth() {
    [[ -n ${ETCD_USER:-} ]] || return 0
    local ep out
    for ep in $ETCD_ENDPOINTS; do
        out=$(curl -sS -f --max-time "$ETCD_TIMEOUT" "${CURL_TLS[@]}" -H 'Content-Type: application/json' \
            -d "$(jq -nc --arg n "$ETCD_USER" --arg p "${ETCD_PASS:-}" '{name:$n,password:$p}')" \
            "$ep/v3/auth/authenticate" 2>/dev/null) || continue
        ETCD_TOKEN=$(jq -r '.token // empty' <<<"$out")
        [[ -n $ETCD_TOKEN ]] && return 0
    done
    return 1
}

# etcd_call <api> <json>: prova gli endpoint in ordine; stampa la risposta JSON
etcd_call() {
    local ep out hdr=()
    for _ in 1 2; do
        [[ -n ${ETCD_USER:-} && -z $ETCD_TOKEN ]] && { etcd_auth || return 1; }
        hdr=(-H 'Content-Type: application/json')
        [[ -n $ETCD_TOKEN ]] && hdr+=(-H "Authorization: $ETCD_TOKEN")
        for ep in $ETCD_ENDPOINTS; do
            if out=$(curl -sS --max-time "$ETCD_TIMEOUT" "${CURL_TLS[@]}" "${hdr[@]}" -d "$2" -w '\n%{http_code}' "$ep/v3/$1" 2>/dev/null); then
                local code=${out##*$'\n'} body=${out%$'\n'*}
                if [[ $code == 200 ]]; then printf '%s' "$body"; return 0; fi
                if [[ $code == 401 || $body == *"invalid auth token"* ]]; then ETCD_TOKEN=""; continue 2; fi
                [[ $code == 4* ]] && { printf '%s' "$body" >&2; return 1; } # errore della richiesta: inutile riprovare altrove
            fi
        done
        return 1
    done
    return 1
}

range_end() { local p=$1; echo "${p%/}0"; } # "/a/b/" -> "/a/b0": tutte le chiavi con prefisso "/a/b/"

kv_put() { # kv_put <chiave> <valore> [lease]
    etcd_call kv/put "$(jq -nc --arg k "$1" --arg v "$2" --arg l "${3:-0}" \
        '{key:($k|@base64),value:($v|@base64)} + (if $l != "0" then {lease:$l} else {} end)')" >/dev/null
}
KV_VAL="" KV_REV=""
kv_read() { # imposta KV_VAL e KV_REV; ritorna 1 se assente, 2 se etcd non risponde
    local out
    KV_VAL="" KV_REV=""
    out=$(etcd_call kv/range "$(jq -nc --arg k "$1" '{key:($k|@base64)}')") || return 2
    KV_REV=$(jq -r '.kvs[0].mod_revision // empty' <<<"$out")
    [[ -n $KV_REV ]] || return 1
    KV_VAL=$(jq -r '.kvs[0].value // "" | @base64d' <<<"$out")
}
kv_get() { kv_read "$1" || return; printf '%s\n' "$KV_VAL"; } # stampa il valore
kv_list() { # kv_list <prefisso/>: righe "suffisso<TAB>valore"
    local out
    out=$(etcd_call kv/range "$(jq -nc --arg k "$1" --arg e "$(range_end "$1")" '{key:($k|@base64),range_end:($e|@base64)}')") || return 2
    jq -r --arg p "$1" '.kvs[]? | [(.key|@base64d|ltrimstr($p)), (.value // "" | @base64d)] | @tsv' <<<"$out"
}
kv_del() { etcd_call kv/deleterange "$(jq -nc --arg k "$1" '{key:($k|@base64)}')" >/dev/null; }
kv_create() { # crea la chiave solo se non esiste (transazione atomica): 0 = creata
    local out
    out=$(etcd_call kv/txn "$(jq -nc --arg k "$1" --arg v "$2" --arg l "${3:-0}" '
        {compare:[{key:($k|@base64),result:"EQUAL",target:"CREATE",create_revision:"0"}],
         success:[{request_put:({key:($k|@base64),value:($v|@base64)} + (if $l != "0" then {lease:$l} else {} end))}]}')") || return 2
    [[ $(jq -r '.succeeded // false' <<<"$out") == true ]]
}
lease_grant() { etcd_call lease/grant "{\"TTL\":\"$1\"}" | jq -r '.ID // empty'; }
lease_alive() { # rinnova il lease: 0 se ancora valido
    local out
    out=$(etcd_call lease/keepalive "{\"ID\":\"$1\"}") || return 2
    [[ $(jq -r '.result.TTL // "0"' <<<"$out") != 0 ]]
}

# ---------------------------------------------------------------------------
# controlli
# ---------------------------------------------------------------------------
http_check() { # http_check <url> [ip]: con ip, connessione forzata a quell'IP (come --resolve)
    local url=$1 ip=${2:-} host port args=()
    if [[ -n $ip ]]; then
        host=${url#*://}; host=${host%%/*}
        if [[ $host == *:* ]]; then port=${host##*:}; host=${host%:*}
        elif [[ $url == https:* ]]; then port=443; else port=80; fi
        args=(--resolve "$host:$port:$ip")
    fi
    curl -fsS -o /dev/null --max-time "$TIMEOUT" "${args[@]}" "$url" 2>/dev/null
}

network_ok() { # maggioranza dei WEB_PROBES; altrimenti diagnostica e ERRORE RETE nel log
    local p ok=0 tot=0 pok=0 ptot=0 gw gws cause
    for p in $WEB_PROBES; do tot=$((tot + 1)); http_check "$p" && ok=$((ok + 1)); done
    ((tot == 0 || ok * 2 > tot)) && return 0
    for p in $PING_PROBES; do ptot=$((ptot + 1)); ping -c 2 -i 1 -W 2 "$p" >/dev/null 2>&1 && pok=$((pok + 1)); done
    gw=$(default_gw) || gw=""
    if [[ -z $gw ]]; then gws=ASSENTE; elif ping -c 2 -i 1 -W 2 "$gw" >/dev/null 2>&1; then gws=OK; else gws=KO; fi
    if ((ptot > 0 && pok * 2 > ptot)); then cause="connettività IP ok ma HTTP/DNS KO"
    elif [[ $gws != OK ]]; then cause="rete locale/gateway irraggiungibile"
    else cause="gateway ok, uplink/routing KO"; fi
    log "ERRORE RETE: $cause (web $ok/$tot, ping $pok/$ptot, gateway ${gw:-n/d} $gws)"
    return 1
}

# ---------------------------------------------------------------------------
# azioni: Hetzner Robot, alert, hook
# ---------------------------------------------------------------------------
robot_active() { # stampa active_server_ip del failover IP
    curl -fsS --max-time 30 -u "$ROBOT_USER:$ROBOT_PASS" "${ROBOT_URL%/}/failover/$1" | jq -r '.failover.active_server_ip // empty'
}
# robot_route <monitor> <da> <a> <etichetta>: sposta il failover IP solo se punta su <da>
robot_route() {
    local m=$1 from=$2 to=$3 label=$4 fip=${M_FIP[$1]} active out code
    [[ -n $ROBOT_USER ]] || { ROUTE_MSG="ROBOT_USER non configurato"; return 1; }
    active=$(robot_active "$fip") || { ROUTE_MSG="lettura stato Robot fallita"; return 1; }
    if [[ $active == "$to" ]]; then ROUTE_MSG="$fip già instradato sul $label $to"; return 0; fi
    [[ $active == "$from" ]] || { ROUTE_MSG="active_server_ip=$active non è né master né slave"; return 1; }
    http_check "${M_URL[$m]}" "$to" || { ROUTE_MSG="$label $to non risponde: switch annullato"; return 1; }
    # lo switch richiede ~90-110 s: la risposta arriva a routing completato
    out=$(curl -sS --max-time 180 -u "$ROBOT_USER:$ROBOT_PASS" -d "active_server_ip=$to" -w '\n%{http_code}' "${ROBOT_URL%/}/failover/$fip")
    code=${out##*$'\n'}
    case $code in
        200) ROUTE_MSG="$fip: $from -> $to"; return 0 ;;
        409) ROUTE_MSG="$fip già instradato su $to (409)"; return 0 ;;
        *) ROUTE_MSG="switch fallito HTTP $code: $(jq -r '.error.message // empty' <<<"${out%$'\n'*}" 2>/dev/null)"; return 1 ;;
    esac
}

alert() {
    [[ -n $TELEGRAM_CID && -n $TELEGRAM_TKN ]] || { log "alert (Telegram non configurato): $*"; return 0; }
    curl -sSf --max-time 15 -X POST "https://api.telegram.org/bot$TELEGRAM_TKN/sendMessage" \
        -d chat_id="$TELEGRAM_CID" --data-urlencode text="$*" >/dev/null 2>&1 || log "alert non inviato: $*"
}

run_hooks() { # run_hooks <evento> <monitor> <esito> <messaggio>
    local h
    [[ -d $HOOK_DIR ]] || return 0
    for h in "$HOOK_DIR"/*; do
        [[ -f $h && -x $h ]] || continue
        ONODA_EVENT=$1 ONODA_MONITOR=$2 ONODA_OK=$3 ONODA_MESSAGE=$4 ONODA_NODE=$NODE_ID \
            ONODA_URL=${M_URL[$2]} ONODA_FAILOVER_IP=${M_FIP[$2]} ONODA_MASTER_IP=${M_MIP[$2]} ONODA_SLAVE_IP=${M_SIP[$2]} \
            timeout 300 "$h" >>"$LOG_FILE" 2>&1 || log "hook $h terminato con errore"
    done
}

# eseguito in background dal nodo che ha ottenuto il lock /fail
do_switch() {
    local m=$1 now
    now=$(now_ms)
    if robot_route "$m" "${M_MIP[$m]}" "${M_SIP[$m]}" slave; then
        kv_put "$PFX/mon/$m/fail" "$NODE_ID $now $ROUTE_MSG"
        log "[$m] FAILOVER eseguito: $ROUTE_MSG"
        alert "🔴 onoda FAILOVER $m (${M_URL[$m]}): $ROUTE_MSG - nodo $NODE_ID"
        run_hooks switch "$m" 1 "$ROUTE_MSG"
    else
        kv_del "$PFX/mon/$m/fail" # libera il lock
        local l; l=$(lease_grant "$RETRY_AFTER") && kv_put "$PFX/mon/$m/hold" "$NODE_ID $now $ROUTE_MSG" "$l"
        log "[$m] failover NON riuscito: $ROUTE_MSG (nuovo tentativo tra ${RETRY_AFTER}s)"
        alert "⚠️ onoda: failover di $m NON riuscito: $ROUTE_MSG - nodo $NODE_ID"
        run_hooks switch "$m" 0 "$ROUTE_MSG"
    fi
}

# ---------------------------------------------------------------------------
# demone
# ---------------------------------------------------------------------------
declare -A FAIL_SINCE=() VOTED=() DECISION=() LAST_REMIND=()
LEASE="" CONF_REV=""

decide() { [[ ${DECISION[$1]:-} == "$2" ]] || { DECISION[$1]=$2; log "[$1] $2"; }; }

sync_config() { # aggiorna la copia locale se su etcd c'è una revisione diversa
    local txt rc tmp
    kv_read "$PFX/config"; rc=$?
    ((rc == 0)) || return $rc
    txt=$KV_VAL
    [[ $KV_REV == "$CONF_REV" ]] && return 0
    tmp=$(mktemp "$SHARED_CONF.XXXXXX") || return 1
    printf '%s\n' "$txt" >"$tmp"
    if parse_shared_conf "$tmp" 2>>"$LOG_FILE"; then
        chmod 600 "$tmp" && mv -f "$tmp" "$SHARED_CONF"
        [[ -n $CONF_REV ]] && log "configurazione aggiornata da etcd (revisione $KV_REV)"
        CONF_REV=$KV_REV
    else
        rm -f "$tmp"; log "configurazione su etcd non valida (revisione $KV_REV): ignorata"
        parse_shared_conf "$SHARED_CONF" 2>/dev/null
        CONF_REV=$KV_REV
    fi
}

heartbeat() { # lease del nodo: se scade, battito e voti spariscono da etcd
    local ttl=$((CHECK_INTERVAL * 3 + TIMEOUT))
    if [[ -z $LEASE ]] || ! lease_alive "$LEASE"; then
        LEASE=$(lease_grant "$ttl") || { LEASE=""; return 1; }
        VOTED=() # i voti legati al lease precedente non esistono più
    fi
    kv_put "$PFX/nodes/$NODE_ID" "${HOSTNAME:-?} $(now_ms)" "$LEASE"
}

evaluate() { # decide se agire sul monitor $1, per cui questo nodo vota down
    local m=$1 alive votes nv leader
    kv_get "$PFX/mon/$m/fail" >/dev/null; case $? in 0) return ;; 2) decide "$m" "etcd non raggiungibile"; return ;; esac
    kv_get "$PFX/mon/$m/hold" >/dev/null && { decide "$m" "in attesa dopo un tentativo fallito"; return; }
    alive=$(kv_list "$PFX/nodes/" | wc -l) || return
    if ((alive * 2 <= NODES)); then decide "$m" "quorum assente: $alive/$NODES nodi attivi"; return; fi
    votes=$(kv_list "$PFX/mon/$m/down/") || return
    nv=$(grep -c . <<<"$votes")
    if ((nv * 2 <= alive)); then decide "$m" "down non confermato: $nv/$alive nodi"; return; fi
    leader=$(sort -t$'\t' -k2,2n -k1,1 <<<"$votes" | head -n1 | cut -f1) # dt più basso, poi id
    if [[ $leader != "$NODE_ID" ]]; then decide "$m" "confermato $nv/$alive: agisce $leader"; return; fi
    # lock atomico: anche con viste diverse, uno solo riesce a creare /fail
    if kv_create "$PFX/mon/$m/fail" "$NODE_ID $(now_ms) switch in corso"; then
        decide "$m" "confermato $nv/$alive: agisco io"
        do_switch "$m" &
    fi
}

check_monitor() {
    local m=$1 now
    now=$(now_s)
    if http_check "${M_URL[$m]}"; then
        if [[ -n ${FAIL_SINCE[$m]:-} ]]; then log "[$m] servizio UP"; fi
        unset 'FAIL_SINCE[$m]' 'DECISION[$m]'
        [[ -n ${VOTED[$m]:-} ]] && kv_del "$PFX/mon/$m/down/$NODE_ID" && unset 'VOTED[$m]'
        return
    fi
    [[ -n ${FAIL_SINCE[$m]:-} ]] || { FAIL_SINCE[$m]=$now; log "[$m] check fallito"; }
    if [[ -z ${VOTED[$m]:-} && -n $LEASE ]] && ((now - FAIL_SINCE[$m] >= DOWN_AFTER)); then
        network_ok || return
        if kv_put "$PFX/mon/$m/down/$NODE_ID" "$(now_ms)" "$LEASE"; then
            VOTED[$m]=1; log "[$m] DOWN dichiarato, voto registrato su etcd"
        fi
    fi
    [[ -n ${VOTED[$m]:-} ]] && evaluate "$m"
}

remind() { # promemoria per i monitor commutati da questo nodo
    local m val node now
    now=$(now_s)
    for m in "${MONITORS[@]}"; do
        val=$(kv_get "$PFX/mon/$m/fail") || continue
        node=${val%% *}
        [[ $node == "$NODE_ID" && $val != *"switch in corso"* ]] || continue
        if ((now - ${LAST_REMIND[$m]:-0} >= REMIND_INTERVAL)); then
            [[ -n ${LAST_REMIND[$m]:-} ]] && alert "⏰ onoda REMIND: $m (${M_URL[$m]}) è in failover su ${M_SIP[$m]} dal nodo $node"
            LAST_REMIND[$m]=$now
        fi
    done
}

cmd_run() {
    load_node_conf
    mkdir -p "$ONODA_DIR"
    sync_config
    [[ -r $SHARED_CONF ]] || die "nessuna configurazione: pubblicarla con 'onoda.sh config push <file>'"
    [[ -n $CONF_REV ]] || parse_shared_conf "$SHARED_CONF" || die "$SHARED_CONF non valido"
    log "avvio nodo $NODE_ID: ${#MONITORS[@]} monitor, $NODES nodi previsti, etcd: $ETCD_ENDPOINTS"
    trap 'log "arresto"; [[ -n $LEASE ]] && etcd_call lease/revoke "{\"ID\":\"$LEASE\"}" >/dev/null; exit 0' TERM INT
    local m
    while :; do
        sync_config || log "etcd non raggiungibile: uso la configurazione locale"
        heartbeat || log "heartbeat su etcd fallito"
        for m in "${MONITORS[@]}"; do check_monitor "$m"; done
        remind
        sleep "$CHECK_INTERVAL" & wait $!
    done
}

# ---------------------------------------------------------------------------
# comandi
# ---------------------------------------------------------------------------
init_cli() { load_node_conf; sync_config >/dev/null 2>&1 || parse_shared_conf "$SHARED_CONF" 2>/dev/null; }

cmd_status() {
    init_cli
    local m line
    echo "nodo: $NODE_ID   etcd: $ETCD_ENDPOINTS"
    echo "nodi attivi (previsti $NODES):"
    kv_list "$PFX/nodes/" | while IFS=$'\t' read -r id v; do printf '  %s  %s%s\n' "$id" "${v%% *}" "$([[ $id == "$NODE_ID" ]] && echo '  (questo)')"; done
    for m in "${MONITORS[@]}"; do
        printf '\nmonitor %s  %s\n  failover %s  master %s  slave %s\n' "$m" "${M_URL[$m]}" "${M_FIP[$m]}" "${M_MIP[$m]}" "${M_SIP[$m]}"
        if http_check "${M_URL[$m]}"; then echo "  check da questo nodo: UP"; else echo "  check da questo nodo: KO"; fi
        echo "  voti down: $(kv_list "$PFX/mon/$m/down/" | cut -f1 | tr '\n' ' ')"
        if line=$(kv_get "$PFX/mon/$m/fail"); then echo "  FAIL: $line"; else echo "  fail: no"; fi
        line=$(kv_get "$PFX/mon/$m/hold") && echo "  hold: $line"
    done
}

cmd_config() {
    load_node_conf
    local f tmp txt
    case ${1:-} in
        push)
            f=${2:-$SHARED_CONF}
            [[ -r $f ]] || die "file non leggibile: $f"
            parse_shared_conf "$f" || die "configurazione non valida, non pubblicata"
            kv_put "$PFX/config" "$(<"$f")" || die "scrittura su etcd fallita"
            echo "configurazione pubblicata: i nodi la applicano entro un ciclo di controllo"
            ;;
        pull) sync_config || die "lettura da etcd fallita"; echo "salvata in $SHARED_CONF" ;;
        show) kv_get "$PFX/config" || die "configurazione assente o etcd non raggiungibile" ;;
        edit)
            tmp=$(mktemp) || exit 1
            kv_get "$PFX/config" >"$tmp" || cp "$SHARED_CONF" "$tmp" 2>/dev/null
            while :; do
                "${EDITOR:-vi}" "$tmp"
                parse_shared_conf "$tmp" && break
                confirm "configurazione non valida: modificare di nuovo?" || { rm -f "$tmp"; exit 1; }
            done
            kv_put "$PFX/config" "$(<"$tmp")" || die "scrittura su etcd fallita"
            rm -f "$tmp"; echo "configurazione pubblicata"
            ;;
        *) die "uso: onoda.sh config push [file] | pull | show | edit" ;;
    esac
}

monitor_arg() { [[ -n ${1:-} && -n ${M_URL[$1]:-} ]] || die "monitor sconosciuto: ${1:-} (monitor: ${MONITORS[*]})"; }

cmd_failback() {
    init_cli; monitor_arg "${1:-}"
    local m=$1 val
    val=$(kv_get "$PFX/mon/$m/fail") || die "$m non è in fail"
    echo "fail: $val"
    confirm "Riportare ${M_FIP[$m]} sul master ${M_MIP[$m]} da questo nodo e rimuovere il fail?" || exit 1
    if robot_route "$m" "${M_SIP[$m]}" "${M_MIP[$m]}" master; then
        kv_del "$PFX/mon/$m/fail"
        log "[$m] FAILBACK: $ROUTE_MSG"; echo "ok: $ROUTE_MSG"
        alert "🟢 onoda FAILBACK $m (${M_URL[$m]}): $ROUTE_MSG - nodo $NODE_ID"
        run_hooks failback "$m" 1 "$ROUTE_MSG"
    else
        log "[$m] failback NON riuscito: $ROUTE_MSG"
        alert "⚠️ onoda: failback di $m NON riuscito: $ROUTE_MSG - nodo $NODE_ID"
        run_hooks failback "$m" 0 "$ROUTE_MSG"
        die "$ROUTE_MSG"
    fi
}

cmd_reset() {
    init_cli; monitor_arg "${1:-}"
    kv_get "$PFX/mon/$1/fail" || die "$1 non è in fail"
    confirm "Rimuovere il fail di $1 senza spostare l'IP?" || exit 1
    kv_del "$PFX/mon/$1/fail" && kv_del "$PFX/mon/$1/hold" && log "[$1] fail rimosso manualmente" && echo ok
}

cmd_install() {
    [[ $EUID -eq 0 ]] || die "eseguire come root"
    local self pkgs=() p
    self=$(readlink -f "$0")
    for p in curl jq; do command -v "$p" >/dev/null || pkgs+=("$p"); done
    if ((${#pkgs[@]})); then
        if command -v apk >/dev/null; then apk add --no-cache "${pkgs[@]}"
        elif command -v apt-get >/dev/null; then apt-get update -qq && apt-get install -y -qq "${pkgs[@]}"; fi
    fi
    [[ $self == /usr/local/bin/onoda.sh ]] || install -m 0755 "$self" /usr/local/bin/onoda.sh
    mkdir -p "$ONODA_DIR" "$HOOK_DIR"; chmod 700 "$ONODA_DIR"
    if [[ ! -e $NODE_CONF ]]; then
        cat >"$NODE_CONF" <<'EOF'
# /etc/onoda/node.conf - configurazione LOCALE del nodo (non condivisa)
ETCD_ENDPOINTS="http://10.0.0.1:2379 http://10.0.0.2:2379 http://10.0.0.3:2379"
#ETCD_USER=onoda
#ETCD_PASS=
#ETCD_CACERT=/etc/onoda/etcd-ca.crt
#ETCD_CERT=/etc/onoda/etcd-client.crt
#ETCD_KEY=/etc/onoda/etcd-client.key
#NODE_ID=          # default: MAC dell'interfaccia della route di default
EOF
        chmod 600 "$NODE_CONF"; echo ">> creato $NODE_CONF: impostare ETCD_ENDPOINTS"
    fi
    if [[ -d /run/systemd/system ]]; then
        cat >/etc/systemd/system/onoda.service <<'EOF'
[Unit]
Description=onoda.sh - monitoraggio distribuito
Wants=network-online.target
After=network-online.target etcd.service

[Service]
ExecStart=/usr/local/bin/onoda.sh run
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF
        systemctl daemon-reload && systemctl enable onoda && echo ">> servizio systemd abilitato (avvio: systemctl start onoda)"
    elif command -v openrc-run >/dev/null; then
        cat >/etc/init.d/onoda <<'EOF'
#!/sbin/openrc-run
name="onoda"
description="onoda.sh - monitoraggio distribuito"
command="/usr/local/bin/onoda.sh"
command_args="run"
supervisor="supervise-daemon"
respawn_delay=5
respawn_max=0
depend() { need net; use dns logger etcd; }
EOF
        chmod 755 /etc/init.d/onoda && rc-update add onoda default && echo ">> servizio OpenRC abilitato (avvio: rc-service onoda start)"
    else
        die "né systemd né OpenRC rilevati"
    fi
}

usage() { sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit "${1:-0}"; }

main() {
    ((BASH_VERSINFO[0] >= 5)) || die "serve bash >= 5"
    local cmd=${1:-}; shift || true
    local args=() a
    YES=0
    for a in "$@"; do [[ $a == -y ]] && YES=1 || args+=("$a"); done
    set -- "${args[@]}"
    case $cmd in
        run) cmd_run ;;
        status) cmd_status ;;
        config) cmd_config "$@" ;;
        failback) cmd_failback "$@" ;;
        reset) cmd_reset "$@" ;;
        alert) init_cli; alert "$*" ;;
        install) cmd_install ;;
        -h | --help | help | "") usage ;;
        *) usage 1 ;;
    esac
}
main "$@"
