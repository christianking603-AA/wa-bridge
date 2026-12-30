#!/usr/bin/env bash
# Installs or updates everything after deploy/setup-root.sh and pairing:
# the binary, the bridge, the read connector, the send connector, the media
# worker (when the speech bundle is built) and the send-out folder. Safe to
# run again after every update. Run it from your own account:
#   ./scripts/build.sh && ./scripts/build-whisper.sh
#   sudo ./deploy/install.sh
# Steps:
# 1. installs the binary, units and folders, and the speech bundle to
#    /opt/wa-bridge/whisper (root-owned, read-only for the worker),
# 2. if the bridge is already running, waits until the WhatsApp history sync
#    has been quiet for 10 minutes (a restart mid-sync would lose history),
# 3. starts or restarts the bridge,
# 4. read connector: makes its token the first time (shown once), starts it,
# 5. send connector: same, with its own token. Sending stays OFF until you
#    switch it on yourself,
# 6. media worker: starts it and checks speech to text loaded,
# 7. send-out folder /srv/wa-bridge-outbox (yours, readable by the bridge
#    only) with a shortcut ~/wa-bridge-outbox.
set -euo pipefail
REPO="$(cd "$(dirname "$0")/.." && pwd)"
die() { echo "install: $*" >&2; exit 1; }
[[ $EUID -eq 0 ]] || die "run with sudo"
OWNER="${SUDO_USER:-}"
[[ -n "$OWNER" && "$OWNER" != root ]] || die "run it with sudo from your own account, not from a root shell"
OWNER_HOME="$(getent passwd "$OWNER" | cut -d: -f6)"
id wabridge >/dev/null 2>&1 || die "run deploy/setup-root.sh first"
mountpoint -q /var/lib/wa-bridge || die "the encrypted folder is not mounted (passphrase mode: sudo wa-bridge-unlock)"
[[ -x "$REPO/bin/wa-bridge" ]] || die "build first: ./scripts/build.sh"
B="$REPO/build/whisper"
MEDIA=1
if [[ ! ( -x "$B/venv/bin/python" && -s "$B/model/model.bin" && -f "$B/transcribe.py" ) ]]; then
  MEDIA=0
  echo "note: no speech bundle in build/whisper; the media worker is skipped (run ./scripts/build-whisper.sh, then this again)"
fi
if [[ $MEDIA == 1 ]]; then
  for t in ffmpeg ffprobe pdftotext pdftoppm pdfinfo; do
    command -v "$t" >/dev/null || die "$t is missing (sudo apt install ffmpeg poppler-utils)"
  done
fi
WAB() { runuser -u wabridge -- env WA_BRIDGE_DATA=/var/lib/wa-bridge "$@"; }
active() { systemctl is-active -q "$1" 2>/dev/null; }

echo "== 1. binary, units, folders"
install -o root -g root -m 0755 "$REPO/bin/wa-bridge" /usr/local/bin/wa-bridge
for u in wa-bridge wa-bridge-mcp wa-bridge-send wa-bridge-media; do
  install -o root -g root -m 0644 "$REPO/deploy/$u.service" "/etc/systemd/system/$u.service"
done
for d in session db media run logs import sock mcp derived media-requests; do
  install -d -o wabridge -g wabridge -m 700 "/var/lib/wa-bridge/$d"
done
systemctl daemon-reload
if [[ $MEDIA == 1 ]]; then
  rm -rf /opt/wa-bridge/whisper.new /opt/wa-bridge/whisper.old
  install -d -o root -g root -m 0755 /opt/wa-bridge
  cp -a "$B" /opt/wa-bridge/whisper.new
  chown -R root:root /opt/wa-bridge/whisper.new
  chmod -R go-w,a+rX /opt/wa-bridge/whisper.new
  [[ -d /opt/wa-bridge/whisper ]] && mv /opt/wa-bridge/whisper /opt/wa-bridge/whisper.old
  mv /opt/wa-bridge/whisper.new /opt/wa-bridge/whisper
  rm -rf /opt/wa-bridge/whisper.old
  echo "   speech bundle: $(du -sh /opt/wa-bridge/whisper | cut -f1) in /opt/wa-bridge/whisper"
fi
# Send-out folder: your files, group wabridge so the bridge can read them,
# no one else. setgid keeps new files in the wabridge group.
install -d -o "$OWNER" -g wabridge -m 2750 /srv/wa-bridge-outbox
if [[ ! -e "$OWNER_HOME/wa-bridge-outbox" ]]; then
  ln -s /srv/wa-bridge-outbox "$OWNER_HOME/wa-bridge-outbox"
  chown -h "$OWNER:$OWNER" "$OWNER_HOME/wa-bridge-outbox"
fi

echo "== 2. history sync"
if active wa-bridge; then
  until WAB /usr/local/bin/wa-bridge history-quiet --minutes 10; do echo "   still syncing, checking again in a minute"; sleep 60; done
  echo "   quiet"
else
  echo "   bridge not running yet, nothing to wait for"
fi

echo "== 3. bridge"
systemctl enable -q wa-bridge
systemctl restart wa-bridge
sleep 5
systemctl is-active wa-bridge

echo "== 4. read connector (127.0.0.1:8710/mcp)"
if [[ ! -f /var/lib/wa-bridge/mcp/token.sha256 ]]; then
  WAB /usr/local/bin/wa-bridge mcp-token
  echo
  read -r -p "   Copy this READ token into your password manager, then press Enter. " _
fi
systemctl enable -q wa-bridge-mcp
systemctl restart wa-bridge-mcp

echo "== 5. send connector (127.0.0.1:8711/send)"
if [[ ! -f /var/lib/wa-bridge/mcp/send-token.sha256 ]]; then
  WAB /usr/local/bin/wa-bridge send-token
  echo
  read -r -p "   Copy this SEND token into your password manager, then press Enter. " _
fi
systemctl enable -q wa-bridge-send
systemctl restart wa-bridge-send

echo "== 6. media worker"
if [[ $MEDIA == 1 ]]; then
  LOG=/var/lib/wa-bridge/logs/media.log
  before=$(grep -c "speech to text ready" "$LOG" 2>/dev/null || true)
  systemctl enable -q wa-bridge-media
  systemctl restart wa-bridge-media
  ok=0
  for i in $(seq 1 36); do
    now=$(grep -c "speech to text ready" "$LOG" 2>/dev/null || true)
    if [[ "${now:-0}" -gt "${before:-0}" ]]; then ok=1; break; fi
    if grep -q "speech to text did not start" "$LOG" 2>/dev/null; then break; fi
    sleep 5
  done
  [[ $ok == 1 ]] && echo "   ok: speech to text loaded" || echo "   WARNING: speech to text has not loaded; see $LOG (sudo needed)"
else
  echo "   skipped"
fi

echo "== 7. checks"
sleep 2
for u in wa-bridge wa-bridge-mcp wa-bridge-send; do printf '   %s: %s\n' "$u" "$(systemctl is-active "$u")"; done
[[ $MEDIA == 1 ]] && printf '   wa-bridge-media: %s\n' "$(systemctl is-active wa-bridge-media)"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:8710/mcp || true)
[[ "$code" == 401 ]] && echo "   ok: read connector refuses requests without its token" || echo "   WARNING: read connector returned $code"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:8711/send || true)
[[ "$code" == 401 ]] && echo "   ok: send connector refuses requests without its token" || echo "   WARNING: send connector returned $code"
if runuser -u wabridge -- test -r /srv/wa-bridge-outbox -a -x /srv/wa-bridge-outbox; then
  echo "   ok: the bridge can read the send-out folder (~/wa-bridge-outbox)"
else
  echo "   WARNING: the bridge cannot read /srv/wa-bridge-outbox"
fi
if runuser -u "$OWNER" -- ls /var/lib/wa-bridge >/dev/null 2>&1; then
  echo "   WARNING: $OWNER can open /var/lib/wa-bridge"
else
  echo "   ok: $OWNER cannot open the encrypted folder"
fi
WAB /usr/local/bin/wa-bridge sending status | head -1 | sed 's/^/   /'

sudo -k || true
cat <<'MSG'

Done. Next:
  1. Publish the two connectors on an HTTPS address Claude can reach
     (docs/connecting-claude.md), then add them in Claude with the tokens.
  2. In Claude, set the send tools to ask you every time.
  3. When you are ready for Claude to send, switch sending on:
       sudo -u wabridge /usr/local/bin/wa-bridge sending on
MSG
