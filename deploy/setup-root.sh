#!/usr/bin/env bash
# One-time root setup for the WhatsApp bridge. The owner of the PC runs it
# from their own account (not a root shell), after scripts/build.sh:
#
#   sudo ./deploy/setup-root.sh --unlock tpm          # unlocks itself at boot on this PC only
#   sudo ./deploy/setup-root.sh --unlock passphrase   # you type the passphrase after each boot
#
# It creates the wabridge system user, an encrypted LUKS2 container file
# mounted at /var/lib/wa-bridge (owned by wabridge, mode 0700), installs the
# binary and the systemd unit. It does NOT start the service, pair any
# account, or touch anything else on the machine.
set -euo pipefail

UNLOCK=""
SIZE="60G"
REPO="$(cd "$(dirname "$0")/.." && pwd)"
BIN="$REPO/bin/wa-bridge"
IMG=/var/lib/wa-bridge.luks
MNT=/var/lib/wa-bridge
NAME=wabridge
OWNER="${SUDO_USER:-}"

die() { echo "setup: $*" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --unlock) UNLOCK="${2:-}"; shift 2 ;;
    --size) SIZE="${2:-}"; shift 2 ;;
    *) die "unknown option $1" ;;
  esac
done

[[ $EUID -eq 0 ]] || die "run with sudo"
[[ -n "$OWNER" && "$OWNER" != root ]] || die "run it with sudo from your own account, not from a root shell"
[[ "$UNLOCK" == tpm || "$UNLOCK" == passphrase ]] || die "choose --unlock tpm or --unlock passphrase "
command -v cryptsetup >/dev/null || die "cryptsetup is not installed (sudo apt install cryptsetup)"
[[ -x "$BIN" ]] || die "build first: $BIN is missing (run scripts/build.sh first, without sudo)"
if [[ "$UNLOCK" == tpm ]]; then
  [[ -e /dev/tpmrm0 ]] || die "no TPM found; use --unlock passphrase"
fi

echo "== 1. wabridge system user"
if id wabridge >/dev/null 2>&1; then
  echo "   exists"
else
  useradd --system --user-group --home-dir "$MNT" --no-create-home --shell /usr/sbin/nologin wabridge
  echo "   created"
fi
if id -nG "$OWNER" | tr ' ' '\n' | grep -qx wabridge; then
  die "$OWNER is in the wabridge group; remove it first"
fi

echo "== 2. encrypted container $IMG ($SIZE)"
if [[ -e "$IMG" ]] && cryptsetup isLuks "$IMG"; then
  echo "   exists, not reformatting"
else
  # A file that is not LUKS yet is left over from an attempt that stopped
  # (for example, passphrases that did not match). It holds no data.
  rm -f "$IMG"
  truncate -s "$SIZE" "$IMG"
  chmod 600 "$IMG"
  echo
  echo "   Choose the RECOVERY PASSPHRASE now. Keep it somewhere safe outside this PC."
  echo "   Without it (and if the TPM ever refuses) the WhatsApp log cannot be opened."
  until cryptsetup luksFormat --type luks2 --verify-passphrase "$IMG"; do
    echo "   That did not work (passphrases must match). Try again, or press Ctrl-C to stop."
  done
fi
if [[ "$UNLOCK" == tpm ]] && ! cryptsetup luksDump "$IMG" | grep -q systemd-tpm2; then
  LOOP="$(losetup --find --show "$IMG")"
  trap 'losetup -d "$LOOP" 2>/dev/null || true' EXIT
  echo "   Binding a second key to this PC's TPM (enter the recovery passphrase once more):"
  until systemd-cryptenroll --tpm2-device=auto --tpm2-pcrs=7 "$LOOP"; do
    echo "   That did not work. Try the recovery passphrase again, or press Ctrl-C to stop."
  done
  losetup -d "$LOOP"; trap - EXIT
fi

echo "== 3. open and mount"
if [[ ! -e /dev/mapper/$NAME ]]; then
  if [[ "$UNLOCK" == tpm ]]; then
    /usr/lib/systemd/systemd-cryptsetup attach "$NAME" "$IMG" - tpm2-device=auto \
      || cryptsetup open "$IMG" "$NAME"
  else
    cryptsetup open "$IMG" "$NAME"
  fi
fi
if ! blkid /dev/mapper/$NAME >/dev/null 2>&1; then
  mkfs.ext4 -q -L wabridge /dev/mapper/$NAME
fi
mkdir -p "$MNT"
chmod 700 "$MNT"   # the empty mount point too
if ! mountpoint -q "$MNT"; then
  mount -o noatime /dev/mapper/$NAME "$MNT"
fi
chown wabridge:wabridge "$MNT"
chmod 700 "$MNT"
for d in session db media run logs import; do
  install -d -o wabridge -g wabridge -m 700 "$MNT/$d"
done

echo "== 4. unlock at boot"
cp -n /etc/crypttab /etc/crypttab.before-wa-bridge 2>/dev/null || true
cp -n /etc/fstab /etc/fstab.before-wa-bridge
touch /etc/crypttab
sed -i '/^wabridge[[:space:]]/d' /etc/crypttab
sed -i '\#^/dev/mapper/wabridge[[:space:]]#d' /etc/fstab
if [[ "$UNLOCK" == tpm ]]; then
  echo "wabridge $IMG none luks,tpm2-device=auto,nofail" >> /etc/crypttab
  echo "/dev/mapper/wabridge $MNT ext4 defaults,noatime,nofail,x-systemd.requires=systemd-cryptsetup@wabridge.service 0 2" >> /etc/fstab
else
  echo "wabridge $IMG none luks,noauto,nofail" >> /etc/crypttab
  echo "/dev/mapper/wabridge $MNT ext4 defaults,noatime,noauto,nofail 0 2" >> /etc/fstab
  install -o root -g root -m 0755 "$REPO/deploy/wa-bridge-unlock" /usr/local/sbin/wa-bridge-unlock
  echo "   after each reboot: sudo wa-bridge-unlock"
fi

echo "== 5. binary and service unit (not started)"
install -o root -g root -m 0755 "$BIN" /usr/local/bin/wa-bridge
install -o root -g root -m 0644 "$REPO/deploy/wa-bridge.service" /etc/systemd/system/wa-bridge.service
systemctl daemon-reload

echo "== 6. checks"
fail=0
if runuser -u "$OWNER" -- ls "$MNT" >/dev/null 2>&1; then
  echo "   FAIL: $OWNER can list $MNT"; fail=1
else
  echo "   ok: $OWNER cannot open $MNT"
fi
if runuser -u "$OWNER" -- cat "$IMG" >/dev/null 2>&1; then
  echo "   FAIL: $OWNER can read the container file"; fail=1
else
  echo "   ok: $OWNER cannot read the container file"
fi
cryptsetup status "$NAME" | grep -E 'type|cipher' | sed 's/^/   /'
[[ $fail -eq 0 ]] || die "isolation checks failed"

cat <<EOF

Done. Nothing is running yet. Next, with your phone(s) in hand, link each
WhatsApp number you want logged (one or both):
  sudo -u wabridge /usr/local/bin/wa-bridge pair --account personal
  sudo -u wabridge /usr/local/bin/wa-bridge pair --account work
  sudo systemctl enable --now wa-bridge
EOF
