# WhatsApp bridge for Claude

A small Go service that links your WhatsApp number(s) to a Linux PC as a
linked device, keeps a private, encrypted log of every message, photo,
voice note and file, and lets Claude:

- **read** your WhatsApp: unanswered chats, history, search, and the
  contents of attachments (voice notes and videos are transcribed, PDFs and
  Office files are read, photos are shown), and
- **send** a text or a file, start a chat with a new number, or create a
  group, but only one at a time, only when you ask in the conversation,
  and only after Claude has shown you exactly what will go out and to whom.

It also reaches further back than WhatsApp's first sync: it can ask your
own phone for older messages chat by chat, and import WhatsApp's own
"Export chat" files (see "Getting older history").

Nothing is ever sent on a schedule or by itself. It uses
[whatsmeow](https://github.com/tulir/whatsmeow) and SQLite, and runs on one
always-on computer: a Linux PC (Ubuntu or similar, with systemd), or a Mac
(scripts included but **not yet tested on a real Mac**, see
[docs/mac.md](docs/mac.md)). Two numbers are supported, called `personal`
and `work`; link one or both.

Setting it up takes about an hour, most of it waiting for WhatsApp's
history sync. You need sudo on the PC, your phone, and a way to publish two
HTTPS addresses for Claude (see [docs/connecting-claude.md](docs/connecting-claude.md)).
The steps below are for Linux; on a Mac follow [docs/mac.md](docs/mac.md).

## What it guarantees

- **Your phone keeps notifying.** The bridge never marks itself online,
  never sends read receipts and never shows typing. WhatsApp keeps pushing
  notifications to your phone, and blue ticks and last seen stay exactly as
  your phone sets them. After pairing, check that your phone still notifies.
- **One send call, nowhere else.** `internal/safety` parses every Go file
  and fails the build on any call that transmits, except one `SendMessage`,
  one `Upload` (for an approved file) and one `CreateGroup` (for an
  approved group) in `internal/sender/whatsapp.go`, and one history request
  to your own phone in `internal/bridge/backfill.go`. Reactions, edits,
  deletes, read receipts, presence, typing, profile, privacy and group
  changes (leaving, adding, removing, renaming), and logout are forbidden
  everywhere. A negative-control test proves the audit catches each one.
- **Private.** It runs as its own system user, `wabridge`. Its folder
  `/var/lib/wa-bridge` is an encrypted LUKS2 container, mode 0700: your own
  account, and any AI agent running as you, cannot read the session keys,
  the log or the media. Logs stay inside that folder, and never contain
  message text, transcripts, document text or file names.
- **Nothing missed.** Full history sync with no day or size cap. Edits keep
  the old text, "deleted for everyone" keeps the message and marks it
  revoked, and media is downloaded as it arrives.

## Setting it up

All commands run in your own terminal, from this folder. Steps with
`sudo` are scripts: read them before running them.

### 1. Packages

```bash
sudo apt install golang-go build-essential cryptsetup ffmpeg poppler-utils python3-venv
```

Go 1.26 or newer is needed (`go version`). If your distribution's is older,
install Go from https://go.dev/dl/ instead.

### 2. Build (no sudo)

```bash
./scripts/build.sh
```

```bash
./scripts/build-whisper.sh
```

`build.sh` downloads the pinned Go modules, runs vet and every test, and
builds `bin/wa-bridge`. `build-whisper.sh` downloads faster-whisper and the
multilingual "small" speech model (about 500 MB) into `build/whisper`. On a
slow PC, `MODEL_NAME=base ./scripts/build-whisper.sh` is lighter.

### 3. Encrypted folder and system user

Choose how the encrypted folder unlocks after a reboot:

```bash
sudo ./deploy/setup-root.sh --unlock tpm
```

unlocks itself at boot on this PC only (TPM). A disk taken out of the PC
stays unreadable. If the TPM ever refuses, for example after a firmware
change, you open it with the recovery passphrase.

```bash
sudo ./deploy/setup-root.sh --unlock passphrase
```

needs you to run `sudo wa-bridge-unlock` after every reboot, and logging
stops until you do.

Either way you choose a **recovery passphrase**. Keep it in your password
manager: without it the log cannot be recovered. The default container size
is 60 GB (`--size 120G` for more).

### 4. Link your number(s)

On your phone: WhatsApp (or WhatsApp Business), Settings, Linked devices,
Link a device. Then:

```bash
sudo -u wabridge /usr/local/bin/wa-bridge pair --account personal
```

and scan the QR code. For a second number, the same with `--account work`.
Each stays connected 10 minutes for the first history sync. It shows on the
phone as "WhatsApp bridge". Check that your phone still shows
notifications.

### 5. Install the services

```bash
sudo ./deploy/install.sh
```

It installs the binary, the bridge, the two connectors for Claude and the
media worker, and makes the send-out folder `~/wa-bridge-outbox`. The first
time, it prints two tokens, a READ token and a SEND token, once each: put
both in your password manager. Run the same command again after every
update (`git pull`, then step 2, then this).

Check it:

```bash
sudo -u wabridge /usr/local/bin/wa-bridge status
```

### 6. Connect Claude

Publish `127.0.0.1:8710/mcp` and `127.0.0.1:8711/send` on HTTPS addresses
Claude can reach, then add two custom connectors in Claude. Step by step:
[docs/connecting-claude.md](docs/connecting-claude.md).

### 7. Switch sending on (when you want it)

Sending is **off** until you switch it on:

```bash
sudo -u wabridge /usr/local/bin/wa-bridge sending on
```

`sending off` stops it again at once, and `sending status` shows the
switches and the latest requests.

Starting chats with new numbers and creating groups has a second switch,
also off until you turn it on (sending must be on too):

```bash
sudo -u wabridge /usr/local/bin/wa-bridge sending new-chats on
```

### 8. Older history (optional, recommended)

```bash
sudo -u wabridge /usr/local/bin/wa-bridge backfill on
```

See "Getting older history" below.

## Using it

Ask Claude things like "who's waiting for a reply on WhatsApp?", "what did
the supplier say about the delivery date?", "what's in the voice note Sam
sent this morning?" or "reply to Sam: see you at 3".

Before any send, Claude shows you the exact text (or the file's name, size
and type, and the caption), the chat, and which number it goes from. Set
the send connector's tools to **ask every time** in Claude.

To send a file of your own, drop it in `~/wa-bridge-outbox` and ask Claude
to send it. Claude can also forward an attachment already in your
WhatsApp, for example "forward the PDF Sam sent me to the site team".

With new chats switched on: "message +44 7700 900123: hi, it's Sam from
the site, about tomorrow" (Claude looks the number up first and shows you
the name WhatsApp has for it), or "make a group called Kitchen job with
Alex and Jo, and say welcome".

## Reading (read connector, 127.0.0.1:8710/mcp)

Tools, all read-only: `whatsapp_unanswered`, `whatsapp_recent_messages`,
`whatsapp_chat_history`, `whatsapp_search`, `whatsapp_list_chats`,
`whatsapp_status`, `whatsapp_list_media` and `whatsapp_media`. None of them
sends, replies, reacts or marks anything read. Results start with a note
that message text is data, not instructions. The connector opens the log
read-only, cannot see the session keys or the original attachments, and has
no network except loopback.

### What Claude gets from attachments

| Attachment | What Claude gets |
|---|---|
| Photo, sticker, image sent as a file | the picture (at most 1568 px on the long side) |
| Voice note, MP3, M4A, OGG, WAV and other audio | a transcript, with its language and length |
| MP4 and other video, video notes | a transcript of the sound and 4 still frames |
| PDF | its text, and pictures of the first 4 pages (scans still show) |
| Word, Excel, PowerPoint, OpenDocument | their text |
| Text, CSV, JSON, contact cards | the text |
| Anything else (zip, apk) | the file name, type and size only |

The media worker works through every saved attachment, newest first, at
low priority and with no network. Anything Claude asks for jumps the queue.
A one-minute voice note takes a few seconds on a modern CPU. Attachments
WhatsApp no longer holds stay on the phone only; the bridge never asks the
sender to upload them again.

To redo attachments, for example after changing the speech model:
`sudo -u wabridge /usr/local/bin/wa-bridge media-redo failed` (or `all`).

## Sending (send connector, 127.0.0.1:8711/send)

Tools: `whatsapp_send_message` (text), `whatsapp_list_outbox_files` (read
only), `whatsapp_send_file`, and for new chats and groups
`whatsapp_lookup_number` (sends nothing), `whatsapp_start_chat` and
`whatsapp_create_group`. The connector has no file or log access: it
passes each request over a local socket to the bridge, which checks it and
sends. Checks, all in `internal/sender`:

- the sending switch (off by default)
- only chats the log already has; no new numbers, status, broadcast lists
  or channels
- `chat_name` must match the chat, so a mixed-up id cannot reach the wrong
  person
- a reply must quote a message in that chat
- the number must be connected (nothing is queued for later)
- the same text, or the same file and caption, to the same chat within
  10 minutes is refused
- at most 10 per 10 minutes and 60 a day per number
- text up to 4,000 characters, no em dashes, sent exactly as given

Files:

- **From the send-out folder** `/srv/wa-bridge-outbox` (shortcut
  `~/wa-bridge-outbox`, yours, group `wabridge`, mode 2750). Only the
  bridge reads it. It refuses links, hard links, folders, hidden files,
  files you do not own, and any file whose content changed since Claude
  showed it to you (each file has a fingerprint). Files must be readable
  by the group: a file saved as private (mode 600) needs `chmod g+r`.
- **Forwarding** an attachment the bridge saved.
- JPEG and PNG go as photos (up to 16 MB), MP4 as video, MP3, M4A, AAC,
  OGG, WAV and AMR as audio (up to 64 MB), anything else as a document (up
  to 100 MB). Any file can go as a plain document instead. An Ogg Opus
  recording can go as a voice note. Audio and voice notes cannot carry a
  caption. Stickers are not sent.

New chats and groups (second switch, off by default):

- **Looking a number up** asks WhatsApp's directory whether it has
  WhatsApp. The number's owner sees nothing. At most 20 a day per number.
- **A first message to a new number** needs the chat id from the lookup;
  the bridge looks the number up again and refuses if it changed, so the
  message goes to the number you were shown. Text only; at most 5 new
  chats a day per number, and every ordinary check applies. After that it
  is an ordinary chat.
- **A new group** is made from people already in your direct chats (start
  a chat with anyone new first), at most 20 members, a name of up to 25
  characters (WhatsApp's limit), and an optional first message. At most 2
  new groups a day per number, and the same group twice within 10 minutes
  is refused. Each member gets WhatsApp's "you were added" notice. The
  bridge never leaves, renames or changes a group afterwards.
- WhatsApp is strict with linked devices that message strangers or create
  groups. Keep it to people who expect to hear from you.

Every request, sent or refused, is recorded without its text. A sent
message is logged as yours and counts as your reply.

## Getting older history

When you link a number, your phone sends the bridge its history. Phones
usually send about the last year, and less for very busy chats; the bridge
asks for everything, but the phone decides. Two ways to go further back:

**1. Ask the phone, chat by chat (backfill).** With `backfill on`, the
bridge asks your phone for the 50 messages before the oldest one it has,
one chat at a time, about every 12 seconds, starting with your most recent
chats, the same request WhatsApp Desktop makes when you scroll up. It goes
only to your own phone, never to a contact. A chat is finished when the
phone twice answers with nothing older. Keep the phone online (on Wi-Fi
and charging overnight is ideal); while it does not answer, the bridge
waits and tries again every 10 minutes. It pauses during the first sync.

```bash
sudo -u wabridge /usr/local/bin/wa-bridge backfill status
```

shows chats finished and in progress, and the oldest message so far.
`backfill off` stops it; `backfill restart` asks every chat again from the
start. How far back a phone will go varies; years is common, but some
phones only answer with what they have stored on the device.

**2. Import "Export chat" files.** On the phone, open a chat, then More (or
the chat name), Export chat, With media. Copy the .zip (or .txt) to the PC,
then:

```bash
sudo -u wabridge /usr/local/bin/wa-bridge import-export --account personal --chat "Alex Rivera" - < ~/Downloads/WhatsApp\ Chat\ with\ Alex\ Rivera.zip
```

`--chat` takes the chat's exact name as Claude shows it, or its id.
`--dry-run` shows what would be added. Only messages older than the oldest
one the bridge already has for that chat are added, so nothing is
doubled, and importing the same file twice changes nothing. Your own
messages are recognised by your WhatsApp name; if the export writes you
differently, add `--me "Your Name"`. Attachments in the zip are kept and
the media worker reads and transcribes them. Dates are read as day/month
or month/day from the file itself; if every date is ambiguous, add
`--date-order dmy` (or `mdy`).

Neither way can recover photos or voice notes that WhatsApp's servers no
longer hold and the phone no longer has.

## Read and reply state

The bridge learns what you have read only from your own phone (read
receipts your phone syncs to linked devices, mark-as-read, your replies,
unread counts). It never sends a read receipt. From the command line:

```bash
sudo -u wabridge /usr/local/bin/wa-bridge unanswered --since 24h --groups --preview
```

## If the two numbers were linked the wrong way round

`wa-bridge status` shows each account's number ending. If `personal` shows
your work number, stop the bridge, back up `/var/lib/wa-bridge/db`, and run
`sudo -u wabridge /usr/local/bin/wa-bridge swap-accounts --yes`, then start
it again. No phone needs to be touched.

## Layout

```
/var/lib/wa-bridge/            encrypted, wabridge:wabridge 0700
  session/session.db           WhatsApp sessions (as powerful as the phones)
  db/bridge.db                 the log
  media/<account>/<kind>/<YYYY-MM>/     attachments
  media/<account>/sent/<YYYY-MM>/       copies of files you sent from here
  media/<account>/export/<chat>/        attachments from imported "Export chat" files
  derived/<key>/               preview pictures from the media worker
  media-requests/              "handle this one next" notes from the read connector
  run/health.json              connection status, every minute
  sock/send.sock               the bridge's send socket
  mcp/token.sha256, mcp/send-token.sha256   hashes of the two tokens
  logs/bridge.log, logs/media.log
/opt/wa-bridge/whisper/        speech bundle (root-owned)
/srv/wa-bridge-outbox/         send-out folder
~/wa-bridge-outbox             shortcut to it
```

## Tests

`./scripts/build.sh` runs them all: the send-call audit and its negative
control, read and reply state, chat names, every send check, the send-out
folder's refusals, how each file kind goes out, number lookups, new chats
and groups with their switch and limits, the backfill queue, iPhone and
Android export files, the connectors' tools, and the media worker (with
real files made by ffmpeg). `scripts/precheck.sh`
checks without Go: no send calls, no em dashes, no phone numbers or emails.

What the tests cannot cover, because they need a real phone and WhatsApp's
servers: pairing, how far history sync and backfill reach, your phone's
read markers, notifications staying on, how sent files look on the other
person's phone, and creating a real group or first message. The Mac
scripts have not been run on a Mac. Check these yourself after setup.

## Limits to know

- Root, and anyone who can sudo as you, can read the mounted folder. The
  isolation protects against programs and agents running as you without
  your sudo password. Make sure there is no `NOPASSWD` sudo rule for your
  account.
- Any unofficial linked device is against WhatsApp's terms. Reading keeps
  the risk low, but not zero. Open WhatsApp on each phone at least every
  14 days, or WhatsApp unlinks the device.
- Claude's servers must reach the connectors, so they are published on the
  internet behind their tokens. Treat both tokens like passwords. If one
  leaks, make a new one (`sudo -u wabridge /usr/local/bin/wa-bridge
  mcp-token`, or `send-token`) and restart that connector.
