#!/data/data/com.termux/files/usr/bin/bash
# Instant WhatsApp bridge setup. Safe to re-run.
set -e
FORK="${FORK:-https://github.com/sebastionchristian-png/whatsmeow.git}"
DIR="$HOME/whatsmeow"
ST=/storage/emulated/0

echo "==> packages"
pkg install -y golang git curl >/dev/null 2>&1 || true

echo "==> repo"
if [ -d "$DIR/.git" ]; then
  (cd "$DIR" && git pull --ff-only -q) || true
else
  git clone --depth 1 "$FORK" "$DIR"
fi

echo "==> build"
cd "$DIR"
export GOTOOLCHAIN=auto GOFLAGS=-mod=mod
go get modernc.org/sqlite >/dev/null 2>&1 || true
go build -o "$HOME/instant-wa" ./cmd/instant-wa
echo "built: $HOME/instant-wa"

echo "==> env"
if [ ! -f "$ST/wa.env" ]; then
  echo "missing $ST/wa.env (bridge key + webhook secret)" >&2
  exit 1
fi
cp "$ST/wa.env" "$HOME/wa.env"
chmod 600 "$HOME/wa.env"

echo "==> runner scripts"
cat > "$HOME/wa-start.sh" <<'INNER'
#!/data/data/com.termux/files/usr/bin/bash
. "$HOME/wa.env"
command -v termux-wake-lock >/dev/null 2>&1 && termux-wake-lock || true
mkdir -p "$HOME/wa"
exec "$HOME/instant-wa"
INNER
cat > "$HOME/wa-daemon.sh" <<'INNER'
#!/data/data/com.termux/files/usr/bin/bash
. "$HOME/wa.env"
ST=/storage/emulated/0
command -v termux-wake-lock >/dev/null 2>&1 && termux-wake-lock || true
mkdir -p "$HOME/wa"
pkill -f instant-wa 2>/dev/null || true
sleep 1
setsid nohup "$HOME/instant-wa" >> "$ST/wa.log" 2>&1 < /dev/null &
sleep 2
{
  echo "== daemon $(date -u) =="
  tail -5 "$ST/wa.log" 2>/dev/null
} > "$ST/wa-diag.txt" 2>&1
echo "daemon started. logs: $ST/wa.log"
INNER
cat > "$HOME/wa-cmdwatch.sh" <<'INNER'
#!/data/data/com.termux/files/usr/bin/bash
# Command channel: a file on shared storage is executed and its output written
# back. Lets a remote assistant drive Termux without root or the RUN_COMMAND
# permission (Android blocks shell from entering this app).
ST=/storage/emulated/0
while true; do
  if [ -f "$ST/nm-cmd.sh" ]; then
    mv "$ST/nm-cmd.sh" "$ST/nm-cmd.run" 2>/dev/null || { sleep 2; continue; }
    { echo "=== $(date -u) ==="; bash "$ST/nm-cmd.run" 2>&1; echo "=== exit:$? ==="; } > "$ST/nm-cmd.out" 2>&1
    rm -f "$ST/nm-cmd.run"
  fi
  sleep 2
done
INNER

chmod 755 "$HOME/wa-start.sh" "$HOME/wa-daemon.sh" "$HOME/wa-cmdwatch.sh"
echo "Done. Next:"
echo "  1. ~/wa-daemon.sh      (start the bridge)"
echo "  2. ~/wa-cmdwatch.sh    (optional, lets the assistant drive this terminal)"
