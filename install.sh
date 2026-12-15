#!/bin/sh
# install.sh - installa onoda come servizio su Alpine Linux (OpenRC) o Debian (systemd).
# Uso, come root dalla cartella del repository:  sh install.sh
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

# --- servizio ----------------------------------------------------------------
if [ "$OS" = alpine ]; then
    install -m 0755 "$SRC/dist/onoda.initd" /etc/init.d/onoda
    rc-update add onoda default >/dev/null
    rc-service onoda restart
else
    install -m 0644 "$SRC/dist/onoda.service" /etc/systemd/system/onoda.service
    systemctl daemon-reload
    systemctl enable onoda >/dev/null 2>&1
    systemctl restart onoda
fi
msg "servizio onoda installato, abilitato al boot e avviato"

sleep 2
if [ -f "$DIR/onoda.json" ]; then
    msg "configurazione: $DIR/onoda.json"
    msg "il cluster_token deve essere IDENTICO su tutti i nodi: copiarlo e riavviare il servizio"
fi
msg "web UI: porta 65045 (utente admin, password = cluster_token se OAuth non è configurato)"
