#!/usr/bin/env bash
# One-time setup on a Mac. UNTESTED ON A REAL MAC: see docs/mac.md.
# Run it from your own admin account, after ./scripts/build.sh:
#
#   sudo ./deploy/macos/setup-root.sh --unlock keychain     # opens itself at boot
#   sudo ./deploy/macos/setup-root.sh --unlock passphrase   # you run: sudo wa-bridge-unlock
#
# It creates the hidden service user _wabridge (also answering to wabridge),
# an encrypted APFS disk image (AES-256) in /Library/Application Support/wa-bridge,
# attaches it at /var/lib/wa-bridge (owned by _wabridge, mode 0700), installs
# the binary and the unlock helper. It does NOT start anything or pair any
# account.
#
# keychain mode: a random 64-character key opens the image. It is kept in
# the System keychain (readable by root only) so the image opens at boot,
# and shown to you ONCE as the recovery key: keep it in your password manager.
# passphrase mode: you choose the passphrase; nothing is stored.
set -euo pipefail
UNLOCK=""
SIZE="60g"
REPO="$(cd "$(dirname "$0")/../.." && pwd)"
BIN="$REPO/bin/wa-bridge"
DIR="/Library/Application Support/wa-bridge"
IMG="$DIR/wa-bridge.sparsebundle"
MNT=/var/lib/wa-bridge
SVC=_wabridge
KC=/Library/Keychains/System.keychain
OWNER="${SUDO_USER:-}"
die() { echo "setup: $*" >&2; exit 1; }
while [[ $# -gt 0 ]]; do
  case "$1" in
    --unlock) UNLOCK="${2:-}"; shift 2 ;;
    --size) SIZE="${2:-}"; shift 2 ;;
    *) die "unknown option $1" ;;
  esac
done
[[ "$(uname -s)" == Darwin ]] || die "this is the Mac setup; on Linux use deploy/setup-root.sh"
[[ $EUID -eq 0 ]] || die "run with sudo"
[[ -n "$OWNER" && "$OWNER" != root ]] || die "run it with sudo from your own account, not from a root shell"
[[ "$UNLOCK" == keychain || "$UNLOCK" == passphrase ]] || die "choose --unlock keychain or --unlock passphrase"
[[ -x "$BIN" ]] || die "build first: ./scripts/build.sh (without sudo)"

echo "== 1. service user $SVC"
if dscl . -read /Users/$SVC >/dev/null 2>&1; then
  echo "   exists"
else
  # A free id below 500, so macOS treats it as a hidden system account.
  id=300
  while dscl . -list /Users UniqueID | awk '{print $2}' | grep -qx "$id" || dscl . -list /Groups PrimaryGroupID | awk '{print $2}' | grep -qx "$id"; do id=$((id+1)); done
  [[ $id -lt 500 ]] || die "no free system id below 500"
  dscl . -create /Groups/$SVC
  dscl . -create /Groups/$SVC PrimaryGroupID "$id"
  dscl . -create /Groups/$SVC RealName "WhatsApp bridge"
  dscl . -append /Groups/$SVC RecordName wabridge
  dscl . -create /Users/$SVC
  dscl . -create /Users/$SVC UniqueID "$id"
  dscl . -create /Users/$SVC PrimaryGroupID "$id"
  dscl . -create /Users/$SVC UserShell /usr/bin/false
  dscl . -create /Users/$SVC NFSHomeDirectory /var/empty
  dscl . -create /Users/$SVC RealName "WhatsApp bridge"
  dscl . -create /Users/$SVC Password '*'
  dscl . -create /Users/$SVC IsHidden 1
  dscl . -append /Users/$SVC RecordName wabridge
  echo "   created (id $id)"
fi
if id -Gn "$OWNER" | tr ' ' '\n' | grep -qxE "$SVC|wabridge"; then
  die "$OWNER is in the $SVC group; remove it first"
fi

echo "== 2. encrypted disk image"
install -d -o root -g wheel -m 700 "$DIR"
if [[ -d "$IMG" ]]; then
  echo "   exists, not recreating"
else
  if [[ "$UNLOCK" == keychain ]]; then
    KEY="$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | head -c 64)"
    security add-generic-password -U -s wa-bridge-volume -a wabridge -l "WhatsApp bridge disk image" \
      -T /usr/bin/security -w "$KEY" "$KC"
    echo
    echo "   RECOVERY KEY (shown once; put it in your password manager now):"
    echo
    echo "     $KEY"
    echo
    read -r -p "   Press Enter when it is saved. " _
  else
    read -r -s -p "   Choose the passphrase for the WhatsApp log: " KEY; echo
    read -r -s -p "   Type it again: " KEY2; echo
    [[ -n "$KEY" && "$KEY" == "$KEY2" ]] || die "the passphrases did not match"
  fi
  printf '%s' "$KEY" | hdiutil create -quiet -size "$SIZE" -type SPARSEBUNDLE -fs APFS -volname wabridge \
    -encryption AES-256 -stdinpass "$IMG"
  chmod -R go-rwx "$IMG"
  echo "   created $IMG ($SIZE, grows as it fills)"
fi

echo "== 3. attach"
install -d -o root -g wheel -m 700 "$MNT"
if [[ ! -d "$MNT/db" ]] && ! mount | grep -q " on $MNT \| on /private$MNT "; then
  if [[ -z "${KEY:-}" ]]; then
    if [[ "$UNLOCK" == keychain ]]; then
      KEY="$(security find-generic-password -s wa-bridge-volume -a wabridge -w "$KC")"
    else
      read -r -s -p "   Passphrase: " KEY; echo
    fi
  fi
  printf '%s' "$KEY" | hdiutil attach -quiet -stdinpass -nobrowse -owners on -mountpoint "$MNT" "$IMG"
fi
unset KEY KEY2
chown $SVC:$SVC "$MNT"
chmod 700 "$MNT"
for d in session db media run logs import sock mcp derived media-requests; do
  install -d -o $SVC -g $SVC -m 700 "$MNT/$d"
done
mdutil -i off "$MNT" >/dev/null 2>&1 || true   # keep Spotlight out of the log

echo "== 4. binary and helpers"
install -d -o root -g wheel -m 755 /usr/local/bin /usr/local/libexec/wa-bridge
install -o root -g wheel -m 755 "$BIN" /usr/local/bin/wa-bridge
install -o root -g wheel -m 755 "$REPO/deploy/macos/run" /usr/local/libexec/wa-bridge/run
install -o root -g wheel -m 755 "$REPO/deploy/macos/attach" /usr/local/libexec/wa-bridge/attach
echo "$UNLOCK" > /usr/local/libexec/wa-bridge/unlock-mode
if [[ "$UNLOCK" == passphrase ]]; then
  install -o root -g wheel -m 755 "$REPO/deploy/macos/wa-bridge-unlock" /usr/local/bin/wa-bridge-unlock
  echo "   after each restart of the Mac: sudo wa-bridge-unlock"
fi

echo "== 5. checks"
fail=0
if sudo -u "$OWNER" ls "$MNT" >/dev/null 2>&1; then echo "   FAIL: $OWNER can list $MNT"; fail=1; else echo "   ok: $OWNER cannot open $MNT"; fi
if sudo -u "$OWNER" ls "$IMG" >/dev/null 2>&1; then echo "   FAIL: $OWNER can read the disk image"; fail=1; else echo "   ok: $OWNER cannot read the disk image"; fi
[[ $fail -eq 0 ]] || die "isolation checks failed"
sudo -k || true
cat <<MSG

Done. Nothing is running yet. Next, with your phone(s) in hand:
  sudo -u _wabridge /usr/local/bin/wa-bridge pair --account personal
  sudo -u _wabridge /usr/local/bin/wa-bridge pair --account work     (only for a second number)
  sudo ./deploy/macos/install.sh
MSG
