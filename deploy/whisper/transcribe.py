"""Speech to text for the WhatsApp bridge's media worker.

Runs fully offline with faster-whisper and a model folder on disk. The
worker starts this once and keeps it running: one JSON request per line on
stdin, one JSON answer per line on stdout. The model loads once.

Request:  {"path": "/tmp/x.wav", "max_seconds": 7200, "language": ""}
          The worker converts every recording to 16 kHz mono 16-bit WAV with
          ffmpeg first; this script reads that with the standard library and
          never decodes media itself.
Answer:   {"ok": true, "text": "...", "language": "en", "duration": 12.3, "truncated": false}
          {"ok": false, "error": "..."}

Nothing here prints or logs what was said; errors carry the exception type
and message only.
"""

import json
import os
import sys
import wave

os.environ.setdefault("HF_HUB_OFFLINE", "1")

import numpy as np  # noqa: E402
from faster_whisper import WhisperModel  # noqa: E402


def load_wav(path: str) -> "np.ndarray":
    with wave.open(path, "rb") as w:
        if w.getframerate() != 16000 or w.getnchannels() != 1 or w.getsampwidth() != 2:
            raise ValueError("expected 16 kHz mono 16-bit WAV")
        data = w.readframes(w.getnframes())
    return np.frombuffer(data, dtype=np.int16).astype(np.float32) / 32768.0


def main() -> None:
    model_dir = sys.argv[1]
    threads = int(sys.argv[2]) if len(sys.argv) > 2 else 4
    model = WhisperModel(model_dir, device="cpu", compute_type="int8", cpu_threads=threads, local_files_only=True)
    sys.stdout.write(json.dumps({"ready": True}) + "\n")
    sys.stdout.flush()
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            req = json.loads(line)
            max_s = float(req.get("max_seconds") or 7200)
            segments, info = model.transcribe(
                load_wav(req["path"]),
                beam_size=5,
                vad_filter=True,
                language=(req.get("language") or None),
                condition_on_previous_text=False,
            )
            parts, truncated = [], False
            for seg in segments:
                if seg.start > max_s:
                    truncated = True
                    break
                t = seg.text.strip()
                if t:
                    parts.append(t)
            out = {
                "ok": True,
                "text": " ".join(parts).strip(),
                "language": info.language or "",
                "duration": float(info.duration or 0),
                "truncated": truncated,
            }
        except Exception as e:  # report and keep serving
            out = {"ok": False, "error": (type(e).__name__ + ": " + str(e))[:300]}
        sys.stdout.write(json.dumps(out) + "\n")
        sys.stdout.flush()


if __name__ == "__main__":
    main()
