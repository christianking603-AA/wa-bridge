# Running it on a Mac

It does not run on macOS yet. The Go program itself builds on a Mac, but
the setup around it is Linux-only:

| Linux piece | What a Mac version needs instead |
|---|---|
| `wabridge` system user (`useradd`) | a hidden service user made with `dscl` or `sysadminctl` |
| encrypted LUKS2 container (`cryptsetup`), unlocked by TPM or passphrase | an encrypted APFS disk image (`hdiutil create -encryption AES-256`) owned by that user, attached at boot by a LaunchDaemon, the passphrase in the System keychain |
| systemd units with sandboxing (no network for the media worker, read-only paths, memory limits) | LaunchDaemons (`/Library/LaunchDaemons/*.plist`) running as that user; macOS has no per-service network ban, so the media worker's "offline" guarantee would rest on it never calling the network rather than on the sandbox |
| `deploy/setup-root.sh`, `deploy/install.sh` | Mac versions of both |
| `apt install` packages | Homebrew: `go`, `ffmpeg`, `poppler`, `python@3.12` |
| logs kept out of the journal | logs in the encrypted image, not in the unified log |

Everything else carries over unchanged: the Go code, the tests, the speech
bundle (`scripts/build-whisper.sh`), and how Claude connects
(docs/connecting-claude.md works the same with `cloudflared` or Tailscale
on a Mac).

Things to know before porting:

- A Mac that sleeps drops the WhatsApp connection. It catches up on wake,
  but nothing arrives in Claude while it sleeps. A Mac mini set never to
  sleep works best.
- The isolation is weaker than on Linux unless the service user and the
  disk image are set up carefully: an admin account can read anything once
  the image is attached.

Until a Mac version exists, the simplest route for a Mac user is a small
always-on Linux machine (a mini PC, or a Linux VM that stays on), set up
exactly as the README describes.
