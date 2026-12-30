#!/usr/bin/env bash
# Installs or updates everything on a Mac after deploy/macos/setup-root.sh
# and pairing. UNTESTED ON A REAL MAC: see docs/mac.md. Safe to run again
# after every update. Run it from your own account:
#   ./scripts/build.sh && ./scripts/build-whisper.sh
#   sudo ./deploy/macos/install.sh
# It installs the binary, five LaunchDaemons (attach at boot, bridge, read
# connector, send connector, media worker), the speech bundle in
# /opt/wa-bridge/whisper, and the send-out folder /usr/local/var/wa-bridge-outbox
# with a shortcut ~/wa-bridge-outbox. Sending stays OFF.
set -euo pipefail
REPO="$(cd "$(dirname "$0")/../.." && pwd)"
SVC=_wabridge
DATA=/var/lib/wa-bridge
OUTBOX=/usr/local/var/wa-bridge-outbox
LD=/Library/LaunchDaemons
die() { echo "install: $*" >&2; exit 1; }
[[ "$(uname -s)" == Darwin ]] || die "this is the Mac installer; on Linux use deploy/install.sh"
[[ $EUID -eq 0 ]] || die "run with sudo"
OWNER="${SUDO_USER:-}"
[[ -n "$OWNER" && "$OWNER" != root ]] || die "run it with sudo from your own account, not from a root shell"
OWNER_HOME="$(dscl . -read "/Users/$OWNER" NFSHomeDirectory | awk '{print $2}')"
dscl . -read /Users/$SVC >/dev/null 2>&1 || die "run deploy/macos/setup-root.sh first"
[[ -d "$DATA/db" ]] || die "the encrypted disk image is not attached (passphrase mode: sudo wa-bridge-unlock)"
[[ -x "$REPO/bin/wa-bridge" ]] || die "build first: ./scripts/build.sh"
B="$REPO/build/whisper"
MEDIA=1
[[ -x "$B/venv/bin/python" && -s "$B/model/model.bin" && -f "$B/transcribe.py" ]] || { MEDIA=0; echo "note: no speech bundle; the media worker is skipped (run ./scripts/build-whisper.sh, then this again)"; }
BREW_PATH="/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
if [[ $MEDIA == 1 ]]; then
  for t in ffmpeg ffprobe pdftotext pdftoppm pdfinfo; do
    PATH="$BREW_PATH" command -v "$t" >/dev/null || die "$t is missing (brew install ffmpeg poppler)"
  done
fi
WAB() { sudo -u $SVC env WA_BRIDGE_DATA=$DATA "$@"; }
loaded() { launchctl print "system/$1" >/dev/null 2>&1; }

# plist LABEL USER NICE PROGRAM ARGS...
plist() {
  local label="$1" user="$2" nice="$3"; shift 3
  {
    echo '<?xml version="1.0" encoding="UTF-8"?>'
    echo '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">'
    echo '<plist version="1.0"><dict>'
    echo "  <key>Label</key><string>$label</string>"
    echo '  <key>ProgramArguments</key><array>'
    for a in "$@"; do printf '    <string>%s</string>\n' "$a"; done
    echo '  </array>'
    echo '  <key>RunAtLoad</key><true/>'
    if [[ "$user" != root ]]; then
      echo "  <key>UserName</key><string>$user</string><key>GroupName</key><string>$user</string>"
      echo '  <key>KeepAlive</key><true/><key>ThrottleInterval</key><integer>30</integer>'
      echo "  <key>EnvironmentVariables</key><dict><key>PATH</key><string>$BREW_PATH</string><key>HOME</key><string>/var/empty</string></dict>"
      echo '  <key>Umask</key><integer>63</integer>'
    else
      echo '  <key>StandardOutPath</key><string>/var/log/wa-bridge-attach.log</string>'
      echo '  <key>StandardErrorPath</key><string>/var/log/wa-bridge-attach.log</string>'
    fi
    if [[ "$nice" != 0 ]]; then
      echo "  <key>Nice</key><integer>$nice</integer><key>LowPriorityIO</key><true/><key>ProcessType</key><string>Background</string>"
    fi
    echo '</dict></plist>'
  } > "$LD/$label.plist.new"
  chown root:wheel "$LD/$label.plist.new"; chmod 644 "$LD/$label.plist.new"
  plutil -lint -s "$LD/$label.plist.new" || die "bad plist for $label"
  mv "$LD/$label.plist.new" "$LD/$label.plist"
}
restart() {
  launchctl bootout "system/$1" 2>/dev/null || true
  sleep 1
  launchctl bootstrap system "$LD/$1.plist"
}

echo "== 1. binary, helpers, folders"
install -o root -g wheel -m 755 "$REPO/bin/wa-bridge" /usr/local/bin/wa-bridge
install -d -o root -g wheel -m 755 /usr/local/libexec/wa-bridge
install -o root -g wheel -m 755 "$REPO/deploy/macos/run" /usr/local/libexec/wa-bridge/run
install -o root -g wheel -m 755 "$REPO/deploy/macos/attach" /usr/local/libexec/wa-bridge/attach
for d in session db media run logs import sock mcp derived media-requests; do
  install -d -o $SVC -g $SVC -m 700 "$DATA/$d"
done
install -d -o "$OWNER" -g $SVC -m 2750 "$OUTBOX"
if [[ ! -e "$OWNER_HOME/wa-bridge-outbox" ]]; then
  ln -s "$OUTBOX" "$OWNER_HOME/wa-bridge-outbox"
  chown -h "$OWNER" "$OWNER_HOME/wa-bridge-outbox"
fi
if [[ $MEDIA == 1 ]]; then
  rm -rf /opt/wa-bridge/whisper.new /opt/wa-bridge/whisper.old
  install -d -o root -g wheel -m 755 /opt/wa-bridge
  cp -a "$B" /opt/wa-bridge/whisper.new
  chown -R root:wheel /opt/wa-bridge/whisper.new
  chmod -R go-w,a+rX /opt/wa-bridge/whisper.new
  [[ -d /opt/wa-bridge/whisper ]] && mv /opt/wa-bridge/whisper /opt/wa-bridge/whisper.old
  mv /opt/wa-bridge/whisper.new /opt/wa-bridge/whisper
  rm -rf /opt/wa-bridge/whisper.old
fi

echo "== 2. history sync"
if loaded com.wabridge.bridge; then
  until WAB /usr/local/bin/wa-bridge history-quiet --minutes 10; do echo "   still syncing, checking again in a minute"; sleep 60; done
fi

echo "== 3. LaunchDaemons"
RUN=/usr/local/libexec/wa-bridge/run
plist com.wabridge.attach root 0 /usr/local/libexec/wa-bridge/attach
plist com.wabridge.bridge $SVC 0 $RUN bridge /usr/local/bin/wa-bridge run --outbox "$OUTBOX"
plist com.wabridge.mcp $SVC 0 $RUN mcp /usr/local/bin/wa-bridge mcp --listen 127.0.0.1:8710
plist com.wabridge.send $SVC 0 $RUN send /usr/local/bin/wa-bridge send-mcp --listen 127.0.0.1:8711
# The media worker gets no network at all (macOS sandbox profile).
plist com.wabridge.media $SVC 10 $RUN media /usr/bin/sandbox-exec -p '(version 1)(allow default)(deny network*)' \
  /usr/local/bin/wa-bridge media-worker --threads 4

[[ -f $DATA/mcp/token.sha256 ]] || { WAB /usr/local/bin/wa-bridge mcp-token; echo; read -r -p "   Copy this READ token into your password manager, then press Enter. " _; }
[[ -f $DATA/mcp/send-token.sha256 ]] || { WAB /usr/local/bin/wa-bridge send-token; echo; read -r -p "   Copy this SEND token into your password manager, then press Enter. " _; }
launchctl bootstrap system "$LD/com.wabridge.attach.plist" 2>/dev/null || true
for l in com.wabridge.bridge com.wabridge.mcp com.wabridge.send; do restart $l; done
if [[ $MEDIA == 1 ]]; then restart com.wabridge.media; else launchctl bootout system/com.wabridge.media 2>/dev/null || true; fi

echo "== 4. checks"
sleep 8
for l in com.wabridge.bridge com.wabridge.mcp com.wabridge.send com.wabridge.media; do
  st=$(launchctl print "system/$l" 2>/dev/null | awk '/state =/{print $3; exit}')
  printf '   %s: %s\n' "$l" "${st:-not loaded}"
done
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:8710/mcp || true)
[[ "$code" == 401 ]] && echo "   ok: read connector refuses requests without its token" || echo "   WARNING: read connector returned $code (see $DATA/logs/mcp.log, sudo needed)"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:8711/send || true)
[[ "$code" == 401 ]] && echo "   ok: send connector refuses requests without its token" || echo "   WARNING: send connector returned $code"
if sudo -u $SVC test -r "$OUTBOX" -a -x "$OUTBOX"; then echo "   ok: the bridge can read the send-out folder"; else echo "   WARNING: the bridge cannot read $OUTBOX"; fi
if sudo -u "$OWNER" ls "$DATA" >/dev/null 2>&1; then echo "   WARNING: $OWNER can open $DATA"; else echo "   ok: $OWNER cannot open the encrypted log"; fi
if pmset -g | awk '$1=="sleep"{exit ($2==0)?0:1}'; then
  echo "   ok: the Mac does not sleep"
else
  echo "   NOTE: this Mac sleeps when idle, and WhatsApp disconnects while it sleeps."
  echo "         To keep it awake: System Settings, Energy, Prevent automatic sleeping (or: sudo pmset -a sleep 0)"
fi
sudo -k || true
cat <<'MSG'

Done. Next:
  1. Publish the two connectors (docs/connecting-claude.md) and add them in Claude.
  2. Set the send tools to ask every time.
  3. When ready: sudo -u _wabridge /usr/local/bin/wa-bridge sending on
MSG
