#!/usr/bin/env bash
# Checks that need no Go toolchain: no send calls, no em dashes, no
# personal data in the repo. The Go tests do the same checks more strictly.
set -euo pipefail
cd "$(dirname "$0")/.."
fail=0
methods=$(sed -n '/^var Forbidden = \[\]string{/,/^}/p' internal/safety/audit.go | grep -o '"[A-Za-z]*"' | tr -d '"' | grep -v '^$' | paste -sd'|')
hits=$(find . -name '*.go' ! -name '*_test.go' ! -path './internal/safety/*' -print0 \
  | xargs -0 grep -nE "\.($methods)\b|\"($methods)\"" || true)
# Version 2: exactly one SendMessage call, in internal/sender/whatsapp.go.
allowed=$(grep -c '\.SendMessage(' internal/sender/whatsapp.go || true)
[[ "$allowed" == 1 ]] || { echo "FAIL: internal/sender/whatsapp.go must call SendMessage exactly once (found $allowed)"; fail=1; }
# Version 4: exactly one Upload call (the approved file), same file.
uploads=$(grep -c '\.Upload(' internal/sender/whatsapp.go || true)
[[ "$uploads" == 1 ]] || { echo "FAIL: internal/sender/whatsapp.go must call Upload exactly once (found $uploads)"; fail=1; }
# New chats and groups: exactly one CreateGroup call, same file.
groups=$(grep -c '\.CreateGroup(' internal/sender/whatsapp.go || true)
[[ "$groups" == 1 ]] || { echo "FAIL: internal/sender/whatsapp.go must call CreateGroup exactly once (found $groups)"; fail=1; }
# Older history: exactly one SendPeerMessage, a history request, in internal/bridge/backfill.go.
peers=$(grep -c '\.SendPeerMessage(sctx, a\.Client\.BuildHistorySyncRequest(' internal/bridge/backfill.go || true)
[[ "$peers" == 1 ]] || { echo "FAIL: internal/bridge/backfill.go must send exactly one history request (found $peers)"; fail=1; }
hits=$(printf '%s\n' "$hits" | grep -vE '^\./internal/sender/whatsapp\.go:[0-9]+:.*\.(SendMessage|Upload|CreateGroup)\(' \
  | grep -vE '^\./internal/bridge/backfill\.go:[0-9]+:.*\.SendPeerMessage\(sctx, a\.Client\.BuildHistorySyncRequest\(' | grep -v '^$' || true)
if [[ -n "$hits" ]]; then echo "FAIL send call:"; echo "$hits"; fail=1; else echo "ok: only the approved send, upload, group and history-request calls; no receipt, presence, typing or other send calls"; fi
EM="$(printf '\342\200\224')"
if grep -rlI --exclude-dir=.git --exclude-dir=build --exclude-dir=bin "$EM" . ; then echo "FAIL: em dash in the files above"; fail=1; else echo "ok: no em dashes"; fi
if grep -rnIE --exclude-dir=.git --exclude-dir=build --exclude-dir=bin '9715[0-9]{8}|@gmail\.com' . ; then echo "FAIL: phone number or email"; fail=1; else echo "ok: no phone numbers or emails"; fi
for f in deploy/*.sh deploy/wa-bridge-unlock deploy/macos/*.sh deploy/macos/attach deploy/macos/run deploy/macos/wa-bridge-unlock scripts/*.sh; do bash -n "$f" || fail=1; done
echo "ok: shell syntax"
exit $fail
