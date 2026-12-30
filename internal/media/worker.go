// Package media turns saved WhatsApp attachments into things Claude can
// read: transcripts of voice notes, audio and video; the text of PDFs,
// Word, Excel, PowerPoint and plain text files; and small preview images of
// photos, stickers, video frames and document pages.
//
// It runs as its own service (wa-bridge media-worker) with no network at
// all: the speech model is a folder on disk and every converter is a local
// program. It reads the original files and writes only to the log and to
// the derived folder. It holds no WhatsApp session and cannot send.
package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	logstore "wabridge/internal/store"
)

// Tools are the local converters the worker runs.
type Tools struct {
	FFmpeg    string
	FFprobe   string
	PdfToText string
	PdfToPpm  string
	PdfInfo   string
}

// DefaultTools are Ubuntu's paths (ffmpeg and poppler-utils).
func DefaultTools() Tools {
	return Tools{FFmpeg: "/usr/bin/ffmpeg", FFprobe: "/usr/bin/ffprobe", PdfToText: "/usr/bin/pdftotext",
		PdfToPpm: "/usr/bin/pdftoppm", PdfInfo: "/usr/bin/pdfinfo"}
}

// Waiting marks a recording kept for when speech to text is installed.
const Waiting = "waiting: speech to text is not installed"

// Worker processes attachments one at a time.
type Worker struct {
	Store      *logstore.Store
	DataDir    string
	Tools      Tools
	Whisper    *Whisper
	Log        *log.Logger
	MaxSeconds int // longest stretch of a recording that is transcribed
	PreviewPx  int // longest side of a preview image

	idle time.Duration
}

// DerivedDir holds preview images. The read connector may read it.
func DerivedDir(dataDir string) string { return filepath.Join(dataDir, "derived") }

// RequestDir is where the read connector asks for an attachment to be
// handled first. It is the only folder the connector can write to.
func RequestDir(dataDir string) string { return filepath.Join(dataDir, "media-requests") }

// Key names an attachment's derived files and request file.
func Key(account, chat, msgID string) string {
	sum := sha256.Sum256([]byte(account + "\x00" + chat + "\x00" + msgID))
	return hex.EncodeToString(sum[:16])
}

// Request is a request file's content.
type Request struct {
	Account string `json:"account"`
	ChatJID string `json:"chat"`
	MsgID   string `json:"msg_id"`
	Redo    bool   `json:"redo,omitempty"`
}

// WriteRequest asks the worker to handle an attachment next. The read
// connector calls this; a request is only a hint and carries no content.
func WriteRequest(dataDir string, r Request) error {
	dir := RequestDir(dataDir)
	b, _ := json.Marshal(r)
	p := filepath.Join(dir, Key(r.Account, r.ChatJID, r.MsgID)+".req")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (w *Worker) logf(format string, args ...any) {
	if w.Log != nil {
		w.Log.Printf(format, args...)
	}
}

func (w *Worker) init() {
	if w.MaxSeconds <= 0 {
		w.MaxSeconds = 2 * 3600
	}
	if w.PreviewPx <= 0 {
		w.PreviewPx = 1568
	}
	if w.idle == 0 {
		w.idle = 20 * time.Second
	}
}

// Drain handles requests and the whole backlog once, then returns how many
// attachments it handled.
func (w *Worker) Drain(ctx context.Context) (int, error) {
	w.init()
	n := 0
	for ctx.Err() == nil {
		w.requests(ctx)
		batch, err := w.Store.NextMediaWork(ctx, 5)
		if err != nil || len(batch) == 0 {
			return n, err
		}
		for _, it := range batch {
			w.handle(ctx, it)
			n++
		}
	}
	return n, ctx.Err()
}

// Run handles requests first, then the backlog newest first, until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	w.init()
	for _, d := range []string{DerivedDir(w.DataDir), RequestDir(w.DataDir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := w.Whisper.Available(); err != nil {
		w.logf("[media] %v; voice notes and videos wait until it is installed", err)
	} else {
		start := time.Now()
		if err := w.Whisper.Warm(); err != nil {
			w.logf("[media] speech to text did not start: %v", err)
		} else {
			w.logf("[media] speech to text ready (model loaded in %s)", time.Since(start).Round(100*time.Millisecond))
		}
		if n, err := w.Store.ResetMediaText(ctx, "waiting"); err == nil && n > 0 {
			w.logf("[media] %d recordings that were waiting for speech to text are queued again", n)
		}
	}
	defer w.Whisper.Close()
	for ctx.Err() == nil {
		did := w.requests(ctx)
		batch, err := w.Store.NextMediaWork(ctx, 5)
		if err != nil {
			w.logf("[media] backlog: %v", err)
		}
		for _, it := range batch {
			if ctx.Err() != nil {
				return nil
			}
			w.handle(ctx, it)
			did = true
			// Requests jump the queue between backlog items.
			if w.requests(ctx) {
				break
			}
		}
		if !did {
			select {
			case <-ctx.Done():
			case <-time.After(w.idle):
			}
		}
	}
	return nil
}

// requests handles pending request files. It reports whether it did work.
func (w *Worker) requests(ctx context.Context) bool {
	dir := RequestDir(w.DataDir)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	did := false
	for _, e := range ents {
		if ctx.Err() != nil || !strings.HasSuffix(e.Name(), ".req") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(p)
		var r Request
		if err != nil || json.Unmarshal(b, &r) != nil || Key(r.Account, r.ChatJID, r.MsgID)+".req" != e.Name() {
			_ = os.Remove(p)
			continue
		}
		info, _ := e.Info()
		it, status, ok, err := w.Store.MediaWorkFor(ctx, r.Account, r.ChatJID, r.MsgID)
		switch {
		case err != nil:
			continue
		case !ok:
			_ = os.Remove(p)
			continue
		case strings.HasPrefix(status, "saved") && it.Path != "":
			cur, _ := w.Store.GetMediaText(ctx, r.Account, r.ChatJID, r.MsgID)
			if cur == nil || r.Redo || strings.HasPrefix(cur.Status, "failed") {
				w.handle(ctx, it)
				did = true
			}
			_ = os.Remove(p)
		case status == "pending":
			// Not downloaded yet: put it first in the bridge's queue and
			// keep the request until the file arrives (for a day at most).
			_, _ = w.Store.PrioritizeDownload(ctx, r.Account, r.ChatJID, r.MsgID)
			if info != nil && time.Since(info.ModTime()) > 24*time.Hour {
				_ = os.Remove(p)
			}
		default:
			_ = os.Remove(p) // failed or skipped download: nothing to do
		}
	}
	return did
}

func (w *Worker) handle(ctx context.Context, it logstore.MediaWork) {
	start := time.Now()
	res := w.process(ctx, it)
	res.Account, res.ChatJID, res.MsgID, res.SourceSHA = it.Account, it.ChatJID, it.MsgID, it.SHA256
	if ctx.Err() != nil {
		return // shutting down; handle it again next time
	}
	if err := w.Store.SaveMediaText(ctx, res); err != nil {
		w.logf("[media] save %s/%s: %v", it.Account, it.MsgID, err)
		return
	}
	// Ids, kinds, sizes and timings only: never names or content.
	w.logf("[media] %s %s %s: %s (%d previews, %d chars) in %s", it.Account, it.MsgID, it.Kind,
		firstWord(res.Status), len(res.Previews), len([]rune(res.Text)), time.Since(start).Round(100*time.Millisecond))
}

func firstWord(s string) string {
	if i := strings.IndexAny(s, ":"); i > 0 {
		return s[:i]
	}
	return s
}

func (w *Worker) process(ctx context.Context, it logstore.MediaWork) logstore.MediaText {
	fi, err := os.Stat(it.Path)
	if err != nil {
		return logstore.MediaText{Status: "failed: file not readable"}
	}
	if fi.Size() == 0 {
		return logstore.MediaText{Status: "failed: empty file"}
	}
	out := filepath.Join(DerivedDir(w.DataDir), Key(it.Account, it.ChatJID, it.MsgID))
	_ = os.RemoveAll(out)
	if err := os.MkdirAll(out, 0o700); err != nil {
		return logstore.MediaText{Status: "failed: " + err.Error()}
	}
	typ := docType(it.Kind, it.Mime, it.FileName)
	var r logstore.MediaText
	switch typ {
	case "image":
		r = w.image(ctx, it.Path, out, "jpg")
	case "sticker":
		r = w.image(ctx, it.Path, out, "png")
	case "audio":
		r = w.audio(ctx, it.Path)
	case "video":
		frames := 4
		if it.Kind == "gif" || it.Kind == "video-note" {
			frames = 2
		}
		r = w.video(ctx, it.Path, out, frames, it.Kind != "gif")
	case "pdf":
		r = w.pdf(ctx, it.Path, out)
	case "docx", "xlsx", "pptx", "odf":
		text, parts, err := officeText(it.Path, typ)
		r = textResult(text, err, "office")
		if typ == "pptx" || typ == "xlsx" {
			r.Pages = parts
		}
	case "text":
		text, err := plainText(it.Path)
		r = textResult(text, err, "plain")
	default:
		r = logstore.MediaText{Status: "unsupported: this file type has no text or picture to show"}
	}
	r.Previews = rel(out, r.Previews)
	if len(r.Previews) == 0 {
		_ = os.RemoveAll(out)
	}
	return r
}

func textResult(text string, err error, engine string) logstore.MediaText {
	if err != nil {
		return logstore.MediaText{Status: "failed: " + short(err.Error())}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return logstore.MediaText{Status: "empty", Engine: engine}
	}
	return logstore.MediaText{Status: "done", TextKind: "text", Text: text, Engine: engine}
}

// rel turns preview paths into paths relative to the derived folder.
func rel(dir string, paths []string) []string {
	var out []string
	base := filepath.Base(dir)
	for _, p := range paths {
		out = append(out, filepath.Join(base, filepath.Base(p)))
	}
	return out
}

func short(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// run executes a converter with a time limit. Output beyond limit bytes is
// cut off.
func run(ctx context.Context, timeout time.Duration, limit int, name string, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LC_ALL=C.UTF-8"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitWriter{w: &stdout, n: limit}
	cmd.Stderr = &limitWriter{w: &stderr, n: 4096}
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return stdout.Bytes(), fmt.Errorf("%s timed out", filepath.Base(name))
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		return stdout.Bytes(), fmt.Errorf("%s: %s", filepath.Base(name), short(msg))
	}
	return stdout.Bytes(), nil
}

type limitWriter struct {
	w *bytes.Buffer
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if room := l.n - l.w.Len(); room > 0 {
		if len(p) > room {
			l.w.Write(p[:room])
		} else {
			l.w.Write(p)
		}
	}
	return len(p), nil
}

func (w *Worker) scale() string {
	px := strconv.Itoa(w.PreviewPx)
	return "scale=w='min(" + px + ",iw)':h='min(" + px + ",ih)':force_original_aspect_ratio=decrease"
}

func (w *Worker) image(ctx context.Context, in, out, ext string) logstore.MediaText {
	dst := filepath.Join(out, "preview."+ext)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-i", in, "-frames:v", "1", "-vf", w.scale()}
	if ext == "jpg" {
		args = append(args, "-q:v", "4")
	}
	if _, err := run(ctx, 2*time.Minute, 0, w.Tools.FFmpeg, append(args, dst)...); err != nil {
		if strings.Contains(err.Error(), "ANIM") || strings.Contains(strings.ToLower(err.Error()), "animat") {
			return logstore.MediaText{Status: "unsupported: animated sticker"}
		}
		return logstore.MediaText{Status: "failed: " + err.Error()}
	}
	return logstore.MediaText{Status: "done", Previews: []string{dst}, Engine: "ffmpeg"}
}

// probe returns a media file's duration and whether it has sound.
func (w *Worker) probe(ctx context.Context, in string) (float64, bool, bool) {
	b, err := run(ctx, time.Minute, 1<<16, w.Tools.FFprobe, "-v", "error", "-show_entries", "format=duration:stream=codec_type", "-of", "json", in)
	if err != nil {
		return 0, false, false
	}
	var p struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
	}
	if json.Unmarshal(b, &p) != nil {
		return 0, false, false
	}
	d, _ := strconv.ParseFloat(p.Format.Duration, 64)
	var audio, video bool
	for _, s := range p.Streams {
		audio = audio || s.CodecType == "audio"
		video = video || s.CodecType == "video"
	}
	return d, audio, video
}

func (w *Worker) transcribe(ctx context.Context, in string, duration float64) (logstore.MediaText, error) {
	if err := w.Whisper.Available(); err != nil {
		return logstore.MediaText{}, err
	}
	// ffmpeg decodes every format WhatsApp uses (Opus voice notes, MP3,
	// M4A, AAC, the sound of MP4 videos) into the one plain format the
	// speech script reads.
	tmp, err := os.MkdirTemp("", "wa-media-")
	if err != nil {
		return logstore.MediaText{}, err
	}
	defer os.RemoveAll(tmp)
	wav := filepath.Join(tmp, "audio.wav")
	if _, err := run(ctx, 10*time.Minute, 0, w.Tools.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-i", in, "-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "-t", strconv.Itoa(w.MaxSeconds), wav); err != nil {
		return logstore.MediaText{}, err
	}
	t, err := w.Whisper.Transcribe(ctx, wav, duration, w.MaxSeconds)
	if err != nil {
		return logstore.MediaText{}, err
	}
	if duration > float64(w.MaxSeconds) {
		t.Truncated = true
	}
	r := logstore.MediaText{Language: t.Language, DurationS: max(t.Duration, duration), Engine: "whisper"}
	text := strings.TrimSpace(t.Text)
	if t.Truncated {
		text += fmt.Sprintf("\n[transcript stops at %d minutes]", w.MaxSeconds/60)
	}
	if text != "" {
		r.TextKind, r.Text = "transcript", text
	}
	return r, nil
}

func (w *Worker) audio(ctx context.Context, in string) logstore.MediaText {
	d, _, _ := w.probe(ctx, in)
	if err := w.Whisper.Available(); err != nil {
		return logstore.MediaText{Status: Waiting, DurationS: d}
	}
	r, err := w.transcribe(ctx, in, d)
	if err != nil {
		return logstore.MediaText{Status: "failed: " + short(err.Error()), DurationS: d}
	}
	r.Status = "done"
	if r.Text == "" {
		r.Status = "empty"
	}
	return r
}

func (w *Worker) video(ctx context.Context, in, out string, frames int, withSound bool) logstore.MediaText {
	d, hasAudio, hasVideo := w.probe(ctx, in)
	var r logstore.MediaText
	var errs []string
	waiting := false
	if withSound && hasAudio && w.Whisper.Available() != nil {
		waiting = true
	} else if withSound && hasAudio {
		t, err := w.transcribe(ctx, in, d)
		if err != nil {
			errs = append(errs, short(err.Error()))
		} else {
			r = t
		}
	}
	r.DurationS = d
	if hasVideo || d > 0 {
		for i := 0; i < frames; i++ {
			at := 0.0
			if d > 0 {
				at = d * (float64(i) + 0.5) / float64(frames)
			}
			dst := filepath.Join(out, fmt.Sprintf("frame-%d.jpg", i+1))
			_, err := run(ctx, time.Minute, 0, w.Tools.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
				"-ss", strconv.FormatFloat(at, 'f', 2, 64), "-i", in, "-frames:v", "1", "-vf", w.scale(), "-q:v", "5", dst)
			if err == nil {
				if fi, e := os.Stat(dst); e == nil && fi.Size() > 0 {
					r.Previews = append(r.Previews, dst)
					continue
				}
			} else if i == 0 {
				errs = append(errs, err.Error())
			}
		}
	}
	switch {
	case waiting:
		r.Status = Waiting // frames now, the transcript once speech to text is installed
	case r.Text == "" && len(r.Previews) == 0 && len(errs) > 0:
		r.Status = "failed: " + strings.Join(errs, "; ")
	case len(errs) > 0:
		r.Status = "done" // frames without a transcript, or the other way round
		r.Engine = strings.TrimPrefix(r.Engine+"+frames", "+")
	default:
		r.Status = "done"
		if r.Engine == "" {
			r.Engine = "frames"
		}
	}
	return r
}

func (w *Worker) pdf(ctx context.Context, in, out string) logstore.MediaText {
	var r logstore.MediaText
	if b, err := run(ctx, 30*time.Second, 1<<16, w.Tools.PdfInfo, in); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "Pages:") {
				r.Pages, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(l, "Pages:")))
			}
		}
	}
	b, err := run(ctx, 3*time.Minute, 4*MaxTextRunes, w.Tools.PdfToText, "-enc", "UTF-8", "-layout", "-l", "300", in, "-")
	text := capText(strings.TrimSpace(collapseBlank(strings.ReplaceAll(string(b), "\f", "\n\n"))))
	// Page pictures show what the text cannot: scans, stamps, signatures,
	// tables. The first few pages are enough to recognise a document.
	prefix := filepath.Join(out, "page")
	_, perr := run(ctx, 3*time.Minute, 0, w.Tools.PdfToPpm, "-jpeg", "-jpegopt", "quality=75", "-r", "110",
		"-scale-to", strconv.Itoa(w.PreviewPx), "-f", "1", "-l", "4", in, prefix)
	if perr == nil {
		matches, _ := filepath.Glob(prefix + "-*.jpg")
		sort.Strings(matches)
		r.Previews = matches
	}
	r.Engine = "poppler"
	switch {
	case text != "":
		r.Status, r.TextKind, r.Text = "done", "text", text
	case len(r.Previews) > 0:
		r.Status = "done" // a scan: pictures only
	case err != nil:
		r.Status = "failed: " + short(err.Error())
	case perr != nil:
		r.Status = "failed: " + short(perr.Error())
	default:
		r.Status = "empty"
	}
	return r
}
