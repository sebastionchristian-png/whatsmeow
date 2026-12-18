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
cat > "$HOME/wa.env" <<'ENVEOF'
export WA_PORT=8088
export WA_DB=$HOME/wa/store.db
export WA_API_KEY=f9433654adbfdabb1123996cab47dfc4a73bedc28201ea6c
export INSTANT_INSTANCE_ID=d8ecf874-1128-4cd8-bd89-c6efacb8ec28
export WA_QR_FILE=/sdcard/wa-qr.txt
export INSTANT_WEBHOOK=https://skjpznsqyvlonrubtvac.supabase.co/functions/v1/whatsapp-meow-webhook
ENVEOF
chmod 600 "$HOME/wa.env"

cat > "$HOME/wa-start.sh" <<'RUNEOF'
#!/data/data/com.termux/files/usr/bin/bash
. "$HOME/wa.env"
mkdir -p "$HOME/wa"
exec "$HOME/instant-wa"
RUNEOF

cat > "$HOME/wa-tunnel.sh" <<'RUNEOF'
#!/data/data/com.termux/files/usr/bin/bash
exec "$HOME/cloudflared" tunnel --url http://127.0.0.1:8088 --no-autoupdate
RUNEOF

chmod +x "$HOME/wa-start.sh" "$HOME/wa-tunnel.sh"

echo
echo "Done. Next:"
echo "  1. ~/wa-start.sh   (prints QR in the log)"
echo "  2. ~/wa-tunnel.sh  (prints a https://….trycloudflare.com URL)"
echo "  3. send that URL so it can be saved as the instance URL"