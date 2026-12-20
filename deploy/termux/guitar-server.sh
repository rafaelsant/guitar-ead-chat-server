#!/data/data/com.termux/files/usr/bin/bash
# Runs the guitar server on an Android phone in Termux, behind a free
# Cloudflare quick tunnel, and keeps it up to date from the "latest" GitHub
# release. Start it once (or from Termux:Boot); it supervises everything:
#   - cloudflared quick tunnel  -> https://<random>.trycloudflare.com
#   - guitar-server on :8080     (media through Cloudflare TURN only)
#   - every 5 minutes: download a new build if main changed, restart crashed parts
#
# Config lives in ~/guitar/env (see deploy/termux/README.md). Logs: ~/guitar/*.log
set -u

REPO="${GUITAR_REPO:-rafaelsant/guitar-ead-chat-server}"
DIR="$HOME/guitar"
BIN="$DIR/guitar-server"
ASSET="guitar-server-android-arm64"
RELEASE="https://github.com/$REPO/releases/download/latest"
CHECK_EVERY=300

mkdir -p "$DIR"
cd "$DIR" || exit 1
[ -f "$DIR/env" ] || { echo "Missing $DIR/env (see README)"; exit 1; }

log() { echo "$(date '+%F %T') [supervisor] $*" | tee -a "$DIR/supervisor.log"; }

# Keep logs from filling the phone.
trim_logs() {
  for f in "$DIR"/*.log; do
    [ -f "$f" ] && [ "$(stat -c %s "$f")" -gt 5000000 ] && tail -c 1000000 "$f" > "$f.tmp" && mv "$f.tmp" "$f"
  done
}

update_binary() { # returns 0 when a new binary was installed
  curl -fsSL "$RELEASE/SHA256SUMS" -o SHA256SUMS.new 2>/dev/null || { log "update check failed (offline?)"; return 1; }
  want="$(grep " $ASSET\$" SHA256SUMS.new | cut -d' ' -f1)"
  [ -n "$want" ] || { log "no $ASSET in release"; return 1; }
  have="$( [ -f "$BIN" ] && sha256sum "$BIN" | cut -d' ' -f1)"
  [ "$want" = "$have" ] && return 1
  log "downloading new build ${want:0:12}"
  curl -fsSL "$RELEASE/$ASSET" -o "$BIN.new" || { log "download failed"; return 1; }
  [ "$(sha256sum "$BIN.new" | cut -d' ' -f1)" = "$want" ] || { log "checksum mismatch, keeping old build"; rm -f "$BIN.new"; return 1; }
  chmod +x "$BIN.new" && mv "$BIN.new" "$BIN"
  return 0
}

TUNNEL_PID=""; SERVER_PID=""; WS_URL=""

start_tunnel() {
  : > tunnel.log
  cloudflared tunnel --no-autoupdate --url http://localhost:8080 >> tunnel.log 2>&1 &
  TUNNEL_PID=$!
  for _ in $(seq 1 60); do
    host="$(grep -o 'https://[a-z0-9-]*\.trycloudflare\.com' tunnel.log | head -1)"
    if [ -n "$host" ]; then
      WS_URL="wss://${host#https://}/ws"
      log "tunnel up: $WS_URL"
      return 0
    fi
    sleep 1
  done
  log "tunnel did not report a URL; see tunnel.log"
  return 1
}

start_server() {
  [ -x "$BIN" ] || { log "no binary yet"; return 1; }
  (
    set -a; . "$DIR/env"; set +a
    export PUBLIC_WS_URL="$WS_URL"
    export SFU_ICE_TRANSPORT_POLICY="${SFU_ICE_TRANSPORT_POLICY:-relay}"
    exec "$BIN" -port 8080
  ) >> server.log 2>&1 &
  SERVER_PID=$!
  log "server started (pid $SERVER_PID)"
}

stop() { [ -n "$1" ] || return 0; kill "$1" 2>/dev/null; wait "$1" 2>/dev/null; }
alive() { [ -n "$1" ] && kill -0 "$1" 2>/dev/null; }

cleanup() { log "stopping"; stop "$SERVER_PID"; stop "$TUNNEL_PID"; termux-wake-unlock 2>/dev/null; exit 0; }
trap cleanup INT TERM

command -v termux-wake-lock >/dev/null && termux-wake-lock
update_binary
start_tunnel
start_server

while true; do
  sleep "$CHECK_EVERY"
  trim_logs
  if ! alive "$TUNNEL_PID"; then
    log "tunnel died, restarting tunnel and server (URL will change)"
    stop "$SERVER_PID"; start_tunnel; start_server
    continue
  fi
  if update_binary; then
    log "new build installed, restarting server"
    stop "$SERVER_PID"; start_server
  elif ! alive "$SERVER_PID"; then
    log "server not running, restarting"
    start_server
  fi
done
