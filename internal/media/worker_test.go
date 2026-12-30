package media

import (
	"archive/zip"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	logstore "wabridge/internal/store"
)

// The tests run the real converters (ffmpeg, poppler). Speech to text runs
// when WA_TEST_WHISPER_PYTHON and WA_TEST_WHISPER_MODEL point at a venv's
// python and a faster-whisper model folder; otherwise recordings must end
// up waiting for it.

func need(t *testing.T, tools Tools) {
	t.Helper()
	for _, p := range []string{tools.FFmpeg, tools.FFprobe, tools.PdfToText, tools.PdfToPpm, tools.PdfInfo} {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("%s not installed", p)
		}
	}
}

func ff(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("/usr/bin/ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot make the fixture (%v): %s", err, out)
	}
}

const speech = "flite=text='Hello Sam. The invoice is ready. Please call me back on Thursday afternoon.':voice=slt"

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	f.Close()
}

// A minimal one-page PDF with a line of text. pdftotext rebuilds the
// cross-reference table, so offsets need not be exact.
const tinyPDF = `%PDF-1.4
1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj
2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj
3 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >> endobj
4 0 obj << /Length 58 >> stream
BT /F1 18 Tf 20 100 Td (Quotation 4471 Marina tower) Tj ET
endstream endobj
5 0 obj << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> endobj
trailer << /Root 1 0 R >>
%%EOF
`

type fixture struct {
	id, kind, mime, file string
}

func setup(t *testing.T) (*Worker, *logstore.Store, map[string]fixture) {
	t.Helper()
	tools := DefaultTools()
	need(t, tools)
	ctx := context.Background()
	dir := t.TempDir()
	src := filepath.Join(dir, "media")
	os.MkdirAll(src, 0o700)
	p := func(n string) string { return filepath.Join(src, n) }
	ff(t, "-f", "lavfi", "-i", "testsrc=size=2400x1200", "-frames:v", "1", p("photo.jpg"))
	ff(t, "-f", "lavfi", "-i", "testsrc=size=512x512", "-frames:v", "1", p("sticker.webp"))
	ff(t, "-f", "lavfi", "-i", speech, "-c:a", "libopus", "-b:a", "24k", p("voice.ogg"))
	ff(t, "-f", "lavfi", "-i", speech, "-c:a", "libmp3lame", p("song.mp3"))
	ff(t, "-f", "lavfi", "-i", "testsrc=size=640x360:rate=10", "-f", "lavfi", "-i", speech, "-shortest",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", p("clip.mp4"))
	os.WriteFile(p("quote.pdf"), []byte(tinyPDF), 0o600)
	writeZip(t, p("notes.docx"), map[string]string{"word/document.xml": `<w:document xmlns:w="w"><w:body>` +
		`<w:p><w:r><w:t>Site visit</w:t></w:r></w:p><w:p><w:r><w:t>Bring the</w:t></w:r><w:r><w:t xml:space="preserve"> keys</w:t></w:r></w:p></w:body></w:document>`})
	writeZip(t, p("prices.xlsx"), map[string]string{
		"xl/sharedStrings.xml":     `<sst><si><t>Item</t></si><si><t>Tiles</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData><row><c t="s"><v>0</v></c><c><v>Price</v></c></row><row><c t="s"><v>1</v></c><c><v>420</v></c></row></sheetData></worksheet>`,
	})
	os.WriteFile(p("list.txt"), []byte("\xEF\xBB\xBFmilk\neggs\n"), 0o600)
	os.WriteFile(p("app.bin"), []byte{0, 1, 2, 3}, 0o600)

	fx := map[string]fixture{
		"photo":   {"m1", "image", "image/jpeg", ""},
		"sticker": {"m2", "sticker", "image/webp", ""},
		"voice":   {"m3", "voice", "audio/ogg; codecs=opus", ""},
		"song":    {"m4", "document", "audio/mpeg", "song.mp3"},
		"clip":    {"m5", "video", "video/mp4", ""},
		"quote":   {"m6", "document", "application/pdf", "quote.pdf"},
		"notes":   {"m7", "document", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "notes.docx"},
		"prices":  {"m8", "document", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "prices.xlsx"},
		"list":    {"m9", "document", "text/plain", "list.txt"},
		"app":     {"m10", "document", "application/octet-stream", "app.bin"},
	}
	files := map[string]string{"photo": "photo.jpg", "sticker": "sticker.webp", "voice": "voice.ogg", "song": "song.mp3",
		"clip": "clip.mp4", "quote": "quote.pdf", "notes": "notes.docx", "prices": "prices.xlsx", "list": "list.txt", "app": "app.bin"}
	st, err := logstore.Open(ctx, filepath.Join(dir, "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	base := time.Now().Unix() - 1000
	i := 0
	for name, f := range fx {
		i++
		m := logstore.Message{Account: "work", ChatJID: "900@lid", MsgID: f.id, SenderName: "Alex", TS: base + int64(i),
			Kind: f.kind, Mime: f.mime, FileName: f.file, MediaPath: p(files[name]), MediaStatus: "saved", Source: "live"}
		if _, err := st.UpsertMessage(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	w := &Worker{Store: st, DataDir: dir, Tools: tools, PreviewPx: 1568, MaxSeconds: 600}
	py, model := os.Getenv("WA_TEST_WHISPER_PYTHON"), os.Getenv("WA_TEST_WHISPER_MODEL")
	script, _ := filepath.Abs("../../deploy/whisper/transcribe.py")
	w.Whisper = &Whisper{Python: py, Script: script, Model: model, Threads: 4}
	if py == "" || model == "" {
		w.Whisper.Python = filepath.Join(dir, "no-python")
	}
	os.MkdirAll(DerivedDir(dir), 0o700)
	os.MkdirAll(RequestDir(dir), 0o700)
	return w, st, fx
}

func TestWorkerHandlesEveryKind(t *testing.T) {
	w, st, fx := setup(t)
	ctx := context.Background()
	n, err := w.Drain(ctx)
	if err != nil || n != len(fx) {
		t.Fatalf("drained %d of %d: %v", n, len(fx), err)
	}
	speechOK := w.Whisper.Available() == nil
	get := func(name string) *logstore.MediaText {
		t.Helper()
		r, err := st.GetMediaText(ctx, "work", "900@lid", fx[name].id)
		if err != nil || r == nil {
			t.Fatalf("%s: %v %v", name, r, err)
		}
		return r
	}
	previewOK := func(name string, r *logstore.MediaText, want int) {
		t.Helper()
		if len(r.Previews) != want {
			t.Fatalf("%s: %d previews, want %d (%+v)", name, len(r.Previews), want, r)
		}
		for _, p := range r.Previews {
			fi, err := os.Stat(filepath.Join(DerivedDir(w.DataDir), p))
			if err != nil || fi.Size() == 0 || fi.Size() > 900_000 {
				t.Fatalf("%s preview %s: %v", name, p, err)
			}
		}
	}
	if r := get("photo"); r.Status != "done" {
		t.Fatalf("photo %+v", r)
	} else {
		previewOK("photo", r, 1)
		out, _ := exec.Command("/usr/bin/ffprobe", "-v", "error", "-show_entries", "stream=width", "-of", "csv=p=0",
			filepath.Join(DerivedDir(w.DataDir), r.Previews[0])).Output()
		if strings.TrimSpace(string(out)) != "1568" {
			t.Fatalf("photo preview width %q, want 1568", out)
		}
	}
	if r := get("sticker"); r.Status != "done" || !strings.HasSuffix(r.Previews[0], ".png") {
		t.Fatalf("sticker %+v", r)
	}
	for _, name := range []string{"voice", "song"} {
		r := get(name)
		if speechOK {
			if r.Status != "done" || r.TextKind != "transcript" || !strings.Contains(strings.ToLower(r.Text), "invoice") {
				t.Fatalf("%s %+v", name, r)
			}
		} else if r.Status != Waiting {
			t.Fatalf("%s should wait for speech to text: %+v", name, r)
		}
	}
	if r := get("clip"); speechOK && (r.Status != "done" || !strings.Contains(strings.ToLower(r.Text), "thursday")) {
		t.Fatalf("clip %+v", r)
	} else {
		previewOK("clip", r, 4)
	}
	if r := get("quote"); r.Status != "done" || !strings.Contains(r.Text, "Quotation 4471") || r.Pages != 1 {
		t.Fatalf("pdf %+v", r)
	} else {
		previewOK("quote", r, 1)
	}
	if r := get("notes"); r.Status != "done" || r.Text != "Site visit\nBring the keys" {
		t.Fatalf("docx %q %+v", r.Text, r)
	}
	if r := get("prices"); r.Status != "done" || !strings.Contains(r.Text, "Item\tPrice\nTiles\t420") {
		t.Fatalf("xlsx %q", r.Text)
	}
	if r := get("list"); r.Text != "milk\neggs" {
		t.Fatalf("txt %q", r.Text)
	}
	if r := get("app"); !strings.HasPrefix(r.Status, "unsupported") {
		t.Fatalf("bin %+v", r)
	}
	// Search finds words inside documents (and transcripts).
	msgs, err := st.Messages(ctx, logstore.MessageQuery{Text: "quotation marina", IncludeGroups: true, Limit: 10})
	if err != nil || len(msgs) != 1 || msgs[0].MsgID != fx["quote"].id || msgs[0].TextKind != "text" {
		t.Fatalf("search: %+v %v", msgs, err)
	}
	// Nothing is left, and a second pass does nothing.
	if n, _ := w.Drain(ctx); n != 0 {
		t.Fatalf("second drain handled %d", n)
	}
}

func TestRequestsAndRedo(t *testing.T) {
	w, st, fx := setup(t)
	ctx := context.Background()
	w.init()
	// A request is handled before the backlog.
	if err := WriteRequest(w.DataDir, Request{Account: "work", ChatJID: "900@lid", MsgID: fx["quote"].id}); err != nil {
		t.Fatal(err)
	}
	if !w.requests(ctx) {
		t.Fatal("request not handled")
	}
	if r, _ := st.GetMediaText(ctx, "work", "900@lid", fx["quote"].id); r == nil || r.Status != "done" {
		t.Fatalf("%+v", r)
	}
	if ents, _ := os.ReadDir(RequestDir(w.DataDir)); len(ents) != 0 {
		t.Fatalf("request file left behind: %v", ents)
	}
	// A forged request file (name does not match its content) is dropped.
	os.WriteFile(filepath.Join(RequestDir(w.DataDir), "abc.req"), []byte(`{"account":"work","chat":"900@lid","msg_id":"m1"}`), 0o600)
	if w.requests(ctx) {
		t.Fatal("forged request was handled")
	}
	// Waiting recordings are redone once speech to text exists.
	w.Drain(ctx)
	if w.Whisper.Available() != nil {
		n, err := st.ResetMediaText(ctx, "waiting")
		if err != nil || n < 2 {
			t.Fatalf("reset %d %v", n, err)
		}
	}
}

func TestDocTypes(t *testing.T) {
	cases := map[[3]string]string{
		{"document", "application/pdf", "a.PDF"}: "pdf",
		{"document", "", "Report.docx"}:          "docx",
		{"document", "audio/mpeg", "x"}:          "audio",
		{"document", "video/quicktime", "x.mov"}: "video",
		{"document", "text/csv", "x.csv"}:        "text",
		{"document", "image/heic", "x.heic"}:     "image",
		{"document", "application/zip", "x.zip"}: "",
		{"voice", "audio/ogg", ""}:               "audio",
		{"gif", "video/mp4", ""}:                 "video",
	}
	for in, want := range cases {
		if got := docType(in[0], in[1], in[2]); got != want {
			t.Errorf("%v: %q, want %q", in, got, want)
		}
	}
}
