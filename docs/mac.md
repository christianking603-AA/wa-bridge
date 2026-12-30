# Running it on a Mac

> **Not yet tested on a real Mac.** The program compiles for macOS (Apple
> silicon and Intel) and every test passes on Linux, but the Mac setup
> scripts below have never been run on a Mac. Expect to fix small things
> the first time. Please report what you had to change so the scripts can
> be corrected.

Everything except the setup is the same as on Linux: the program, the
tests, the speech bundle, the Claude connectors, the switches, backfill and
export import. What differs:

| | Linux | Mac |
|---|---|---|
| service user | `wabridge` | `_wabridge` (also answers to `wabridge`) |
| encrypted storage | LUKS2 container, TPM or passphrase | APFS disk image, AES-256, key in the System keychain or a passphrase |
| background services | systemd units | LaunchDaemons `com.wabridge.*` |
| no network for the media worker | systemd `PrivateNetwork` | macOS sandbox profile (`sandbox-exec`) |
| send-out folder | `/srv/wa-bridge-outbox` | `/usr/local/var/wa-bridge-outbox` |
| shortcut | `~/wa-bridge-outbox` | `~/wa-bridge-outbox` |

## Before you start

- Use a Mac that stays on. A Mac that sleeps drops the WhatsApp connection
  and catches up on wake, but nothing reaches Claude while it sleeps. A Mac
  mini with automatic sleeping turned off (System Settings, Energy) works
  best.
- An admin account, Homebrew (https://brew.sh) and Apple's command line
  tools (`xcode-select --install`, needed to compile the SQLite part).

## Steps

1. Packages:

   ```bash
   brew install go ffmpeg poppler python
   ```

2. Build (no sudo), from this folder:

   ```bash
   ./scripts/build.sh
   ```

   ```bash
   ./scripts/build-whisper.sh
   ```

3. Encrypted storage and service user. Pick one:

   ```bash
   sudo ./deploy/macos/setup-root.sh --unlock keychain
   ```

   The disk image opens itself when the Mac starts. A random key is kept in
   the System keychain and shown to you once as the **recovery key**: keep
   it in your password manager.

   ```bash
   sudo ./deploy/macos/setup-root.sh --unlock passphrase
   ```

   You choose a passphrase and run `sudo wa-bridge-unlock` after every
   restart of the Mac; logging stops until you do.

4. Link your number(s), phone in hand (WhatsApp, Settings, Linked devices,
   Link a device):

   ```bash
   sudo -u _wabridge /usr/local/bin/wa-bridge pair --account personal
   ```

   and `--account work` for a second number.

5. Install the services:

   ```bash
   sudo ./deploy/macos/install.sh
   ```

   It prints the READ and SEND tokens once each. Run it again after every
   update.

6. Connect Claude: [connecting-claude.md](connecting-claude.md) (cloudflared
   and Tailscale both run on a Mac).

7. Switches, when you are ready:

   ```bash
   sudo -u _wabridge /usr/local/bin/wa-bridge sending on
   ```

   ```bash
   sudo -u _wabridge /usr/local/bin/wa-bridge sending new-chats on
   ```

   ```bash
   sudo -u _wabridge /usr/local/bin/wa-bridge backfill on
   ```

Status and logs:

```bash
sudo -u _wabridge /usr/local/bin/wa-bridge status
```

```bash
sudo launchctl print system/com.wabridge.bridge | head -20
```

Logs are inside the encrypted image, in `/var/lib/wa-bridge/logs/`
(readable with sudo).

## What to check the first time (and report)

- `setup-root.sh` creates the `_wabridge` user and the image, and the final
  checks say your own account cannot open `/var/lib/wa-bridge`.
- After a restart of the Mac (keychain mode), the image attaches by itself
  (`ls /var/lib/wa-bridge` with sudo shows `db`), and the four services are
  running (`sudo launchctl list | grep wabridge`).
- `curl -X POST http://127.0.0.1:8710/mcp` answers 401.
- A voice note gets a transcript (the media worker found ffmpeg and the
  speech bundle). If it did not, see `/var/lib/wa-bridge/logs/media.log`.
- The phone still shows notifications.

## Weaker than on Linux

- macOS has no per-service memory limit or I/O class; the media worker runs
  at low priority instead.
- The media worker's network ban relies on `sandbox-exec`, which Apple
  marks as deprecated though it still works. If a future macOS removes it,
  the worker would have to run without that ban.
- Any admin account can read the image while it is attached, as root can on
  Linux. Make sure no one else has admin rights on that Mac.
