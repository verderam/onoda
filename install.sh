#!/bin/sh
# install.sh - installa onoda come servizio su Alpine Linux (OpenRC) o Debian (systemd).
# Uso, come root dalla cartella del repository:
#   PUBLIC_URL=https://nodo1.example.com:65045 CLUSTER_TOKEN=<token comune> sh install.sh
# PUBLIC_URL e CLUSTER_TOKEN servono solo alla prima installazione (se manca onoda.json);
# senza CLUSTER_TOKEN ne viene generato uno da copiare sugli altri nodi.
# Se ./onoda non esiste e Go è installato, il binario viene compilato.
set -eu

SRC=$(cd "$(dirname "$0")" && pwd)
DIR=/opt/onoda

die() { echo "errore: $*" >&2; exit 1; }
msg() { echo ">> $*"; }

[ "$(id -u)" -eq 0 ] || die "eseguire come root"

# --- sistema ---------------------------------------------------------------
[ -r /etc/os-release ] || die "/etc/os-release non trovato"
. /etc/os-release
case " ${ID:-} ${ID_LIKE:-} " in
    *" alpine "*) OS=alpine ;;
    *" debian "*) OS=debian ;;
    *) die "sistema non supportato: ${PRETTY_NAME:-sconosciuto}" ;;
esac
if [ "$OS" = alpine ]; then
    command -v openrc-run >/dev/null 2>&1 || die "OpenRC non trovato"
else
    [ -d /run/systemd/system ] || die "systemd non attivo"
fi
msg "sistema: ${PRETTY_NAME:-$OS}"

# --- binario ---------------------------------------------------------------
if [ ! -x "$SRC/onoda" ]; then
    command -v go >/dev/null 2>&1 || die "binario ./onoda assente e Go non installato: compilarlo altrove (vedi README)"
    msg "compilazione..."
    (cd "$SRC" && go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o onoda .)
fi

# --- file --------------------------------------------------------------------
mkdir -p "$DIR/actions" "$DIR/db" "$DIR/logs"
[ -e "$DIR/onoda" ] && cp -f "$DIR/onoda" "$DIR/onoda.prev"
install -m 0755 "$SRC/onoda" "$DIR/onoda.new" && mv -f "$DIR/onoda.new" "$DIR/onoda"
[ -e "$DIR/actions/remind.sh.example" ] || install -m 0644 "$SRC/actions/remind.sh.example" "$DIR/actions/"
[ -d /etc/logrotate.d ] && install -m 0644 "$SRC/dist/onoda.logrotate" /etc/logrotate.d/onoda

# --- configurazione iniziale --------------------------------------------------
START=1
if [ ! -f "$DIR/onoda.json" ]; then
    if [ -n "${PUBLIC_URL:-}" ]; then
        TOKEN=${CLUSTER_TOKEN:-$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')}
        umask 077
        printf '{\n  "public_url": "%s",\n  "cluster_token": "%s"\n}\n' "$PUBLIC_URL" "$TOKEN" > "$DIR/onoda.json"
        msg "creato $DIR/onoda.json (gli altri parametri usano i default)"
    else
        START=0
    fi
fi

# --- servizio ----------------------------------------------------------------
if [ "$OS" = alpine ]; then
    install -m 0755 "$SRC/dist/onoda.initd" /etc/init.d/onoda
    rc-update add onoda default >/dev/null
    if [ "$START" -eq 1 ]; then rc-service onoda restart; fi
else
    install -m 0644 "$SRC/dist/onoda.service" /etc/systemd/system/onoda.service
    systemctl daemon-reload
    systemctl enable onoda >/dev/null 2>&1
    if [ "$START" -eq 1 ]; then systemctl restart onoda; fi
fi
if [ "$START" -eq 0 ]; then
    msg "servizio installato e abilitato al boot, NON avviato: manca $DIR/onoda.json."
    msg "rilanciare con PUBLIC_URL=https://<host>:65045 [CLUSTER_TOKEN=...] sh install.sh"
    exit 0
fi
msg "servizio onoda installato, abilitato al boot e avviato"
sleep 2
msg "configurazione: $DIR/onoda.json - il cluster_token deve essere IDENTICO su tutti i nodi"
if [ -f "$DIR/ui-credentials.txt" ]; then msg "credenziali web UI: $DIR/ui-credentials.txt"; fi
msg "API peer: porta 65045 (pubblica) - web UI: http://127.0.0.1:65046 (solo locale, es. ssh -L 65046:127.0.0.1:65046)"
