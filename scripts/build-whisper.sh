#!/usr/bin/env bash
# Builds the speech-to-text bundle for the media worker, as your own user
# (no sudo): a Python venv with faster-whisper plus a Whisper model folder.
# This is the only step that downloads anything (from PyPI and Hugging Face).
# The media worker itself runs with no network at all.
#   ./scripts/build-whisper.sh            -> build/whisper/{venv,model,transcribe.py}
#   MODEL_NAME=base ./scripts/build-whisper.sh   (smaller and faster, less accurate)
# deploy/install.sh then copies it to /opt/wa-bridge/whisper.
# Needs: python3 with venv (sudo apt install python3-venv) and ffmpeg.
set -euo pipefail
cd "$(dirname "$0")/.."
MODEL_NAME="${MODEL_NAME:-small}"
FW_VERSION="${FW_VERSION:-1.2.1}"
command -v python3 >/dev/null || { echo "python3 is missing"; exit 1; }
command -v ffmpeg >/dev/null || { echo "ffmpeg is missing (sudo apt install ffmpeg)"; exit 1; }
OUT=build/whisper
rm -rf "$OUT"
mkdir -p "$OUT"
python3 -m venv "$OUT/venv" || { echo "python3 venv failed (sudo apt install python3-venv)"; exit 1; }
"$OUT/venv/bin/pip" install -q --upgrade pip
"$OUT/venv/bin/pip" install -q "faster-whisper==$FW_VERSION"
"$OUT/venv/bin/python" -I -c "
import sys
from faster_whisper import download_model
download_model(sys.argv[1], output_dir=sys.argv[2])
" "$MODEL_NAME" "$OUT/model"
[[ -s "$OUT/model/model.bin" ]] || { echo "model download failed"; exit 1; }
cp deploy/whisper/transcribe.py "$OUT/transcribe.py"
# Smoke test: a synthetic voice note, transcribed offline. Skipped when this
# ffmpeg has no built-in speech synthesiser (flite).
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
if ffmpeg -hide_banner -loglevel error -y -f lavfi -i "flite=text='The site visit is on Thursday.':voice=slt" -ac 1 -ar 16000 -c:a pcm_s16le "$TMP/t.wav" 2>/dev/null; then
  ans=$(echo "{\"path\":\"$TMP/t.wav\"}" | env -i HF_HUB_OFFLINE=1 PATH=/usr/bin:/bin "$OUT/venv/bin/python" -I "$OUT/transcribe.py" "$OUT/model" 4 2>/dev/null | tail -1)
  echo "$ans" | grep -qi "thursday" || { echo "smoke test failed: $ans"; exit 1; }
  echo "ok: smoke test heard: $(echo "$ans" | python3 -c 'import json,sys; print(json.load(sys.stdin)["text"])')"
else
  echo "note: smoke test skipped (this ffmpeg has no flite)"
fi
echo "ok: $(du -sh "$OUT" | cut -f1) in $OUT"
