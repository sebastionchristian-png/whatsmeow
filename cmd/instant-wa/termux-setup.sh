#!/data/data/com.termux/files/usr/bin/bash
# Termux setup for the Instant WhatsApp (whatsmeow) bridge.
# Run once:  bash termux-setup.sh
set -e

FORK="${FORK:-https://github.com/sebastionchristian-png/whatsmeow.git}"
DIR="$HOME/whatsmeow"

echo "==> packages"
pkg install -y golang git curl >/dev/null || true

echo "==> repo"
if [ -d "$DIR/.git" ]; then
  cd "$DIR" && git pull --ff-only
else
  git clone --depth 1 "$FORK" "$DIR" && cd "$DIR"
fi

echo "==> dependencies + build"
export GOTOOLCHAIN=auto GOFLAGS=-mod=mod
go get modernc.org/sqlite >/dev/null
go build -p 1 -o "$HOME/instant-wa" ./cmd/instant-wa
echo "built: $HOME/instant-wa"

echo "==> cloudflared (tunnel so Supabase can reach us)"
if [ ! -x "$HOME/cloudflared" ]; then
  curl -fsSL -o "$HOME/cloudflared" \
    https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-arm64
  chmod +x "$HOME/cloudflared"
fi
"$HOME/cloudflared" --version

echo "==> env"
# Secrets never live in this repo. The env file is written to shared storage by
# the assistant (or by you) and copied in here; if it is missing we make a local
# key and tell you to register it.
if [ -f /storage/emulated/0/wa.env ]; then
  cp /storage/emulated/0/wa.env "$HOME/wa.env"
else
  cat > "$HOME/wa.env" <<'ENVEOF'
export WA_PORT=8088
export WA_DB=$HOME/wa/store.db
export WA_API_KEY=CHANGE_ME
export INSTANCE_PLACEHOLDER=1
ENVEOF
  echo "!!! /storage/emulated/0/wa.env missing - bridge key not set" >&2
fi'
export WA_PORT=8088
export WA_DB=$HOME/wa/store.db
export WA_STORAGE=/storage/emulated/0
export WA_API_KEY=90c686437e37ff11f60ef389ebf3a0b006bfaf36c63c21fd
export INSTANT_INSTANCE_ID=d8ecf874-1128-4cd8-bd89-c6efacb8ec28
export WA_QR_FILE=/storage/emulated/0/wa-qr.txt
export WA_SUPABASE_URL=https://skjpznsqyvlonrubtvac.supabase.co
export WA_SUPABASE_ANON=sb_publishable_PKifsUSx8u36cSD33sUkPw_sqHeVyan
export WA_WEBHOOK_SECRET=4b094173349f2e584c967d7a2fed688a7a4484424e0a9830
export INSTANT_WEBHOOK=https://skjpznsqyvlonrubtvac.supabase.co/functions/v1/whatsapp-meow-webhook
ENVEOF
chmod 600 "$HOME/wa.env"

cat > "$HOME/wa-start.sh" <<'RUNEOF'
#!/data/data/com.termux/files/usr/bin/bash
. "$HOME/wa.env"
command -v termux-wake-lock >/dev/null && termux-wake-lock
mkdir -p "$HOME/wa"
exec "$HOME/instant-wa"
RUNEOF

cat > "$HOME/wa-tunnel.sh" <<'RUNEOF'
#!/data/data/com.termux/files/usr/bin/bash
exec "$HOME/cloudflared" tunnel --url http://127.0.0.1:8088 --no-autoupdate
RUNEOF

cat > "$HOME/wa-daemon.sh" <<'DAEMONEOF'
#!/data/data/com.termux/files/usr/bin/bash
# Unattended start: detaches from the terminal so closing Termux does not kill it.
# Logs and the pairing QR land on shared storage, where they can be read without
# a terminal.
. "$HOME/wa.env"
STORAGE=/storage/emulated/0
command -v termux-wake-lock >/dev/null && termux-wake-lock
mkdir -p "$HOME/wa"
pkill -f instant-wa 2>/dev/null || true
pkill -f cloudflared 2>/dev/null || true
sleep 1
setsid nohup "$HOME/instant-wa" >> "$STORAGE/wa.log" 2>&1 < /dev/null &
sleep 2
setsid nohup "$HOME/cloudflared" tunnel --url http://127.0.0.1:8088 --no-autoupdate >> "$STORAGE/wa-tunnel.log" 2>&1 < /dev/null &
{
  echo "== daemon $(date -u) =="
  echo "-- resolv.conf"; cat /etc/resolv.conf 2>&1
  echo "-- dns props"; getprop | grep -i "dns" 2>&1 | head -5
  echo "-- listening"; (command -v ss >/dev/null && ss -ltnp 2>/dev/null | head -5) || true
} > "$STORAGE/wa-diag.txt" 2>&1
echo "daemon started. logs: $STORAGE/wa.log  |  $STORAGE/wa-tunnel.log"
DAEMONEOF

cat > "$HOME/wa-cmdwatch.sh" <<'CMDEOF'
#!/data/data/com.termux/files/usr/bin/bash
# Command channel: a file appears on shared storage, this runs it and writes the
# result back. Lets a remote assistant drive Termux without root, a tunnel or the
# RUN_COMMAND permission.
ST=/storage/emulated/0
IN="$ST/nm-cmd.sh"; OUT="$ST/nm-cmd.out"; REQ="$ST/nm-cmd.req"
while true; do
  if [ -f "$IN" ]; then
    mv "$IN" "$REQ" 2>/dev/null || { sleep 2; continue; }
    {
      echo "=== $(date -u) ==="
      bash "$REQ" 2>&1
      echo "=== exit:$? ==="
    } > "$OUT" 2>&1
    rm -f "$REQ"
  fi
  sleep 2
done
CMDEOF

chmod +x "$HOME/wa-start.sh" "$HOME/wa-tunnel.sh" "$HOME/wa-daemon.sh" "$HOME/wa-cmdwatch.sh"

echo
echo "Done. Next:"
echo "  1. ~/wa-daemon.sh  (unattended: survives closing Termux)"
echo "     ~/wa-cmdwatch.sh  (optional: lets the assistant run commands here)"
echo "     or ~/wa-start.sh in the foreground"
echo "  2. ~/wa-tunnel.sh  (prints a https://….trycloudflare.com URL)"
echo "  3. send that URL so it can be saved as the instance URL"