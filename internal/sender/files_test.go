package sender

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	logstore "wabridge/internal/store"
)

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 120, 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func testPNG(t *testing.T) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 40, 20))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// oggPage builds one Ogg page holding one packet.
func oggPage(packet []byte, granule uint64) []byte {
	h := make([]byte, 27)
	copy(h, "OggS")
	binary.LittleEndian.PutUint64(h[6:], granule)
	h[26] = 1
	return append(append(h, byte(len(packet))), packet...)
}

func testOpus(seconds int) []byte {
	head := append([]byte("OpusHead"), 1, 1, 0, 0, 0x80, 0xbb, 0, 0, 0, 0, 0)
	return append(append(oggPage(head, 0), oggPage([]byte("OpusTags"), 0)...), oggPage([]byte{0xfc}, uint64(seconds*48000))...)
}

var mp4Head = []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom\x00\x00\x00\x08free")

func TestPrepareKinds(t *testing.T) {
	cases := []struct {
		name   string
		data   []byte
		sendAs string
		voice  bool
		kind   string
		mime   string
	}{
		{"site.jpg", testJPEG(t, 300, 200), "", false, "image", "image/jpeg"},
		{"plan.png", testPNG(t), "", false, "image", "image/png"},
		{"plan.png", testPNG(t), "document", false, "document", "image/png"},
		{"walkthrough.mp4", mp4Head, "", false, "video", "video/mp4"},
		{"memo.ogg", testOpus(7), "", true, "voice", "audio/ogg; codecs=opus"},
		{"memo.ogg", testOpus(7), "", false, "audio", "audio/ogg; codecs=opus"},
		{"song.mp3", append([]byte("ID3\x03\x00\x00\x00\x00\x00\x00"), make([]byte, 64)...), "", false, "audio", "audio/mpeg"},
		{"quote.pdf", []byte("%PDF-1.4\n%x\n"), "", false, "document", "application/pdf"},
		{"notes.txt", []byte("hello"), "", false, "document", "text/plain"},
		{"data.bin", []byte{1, 2, 3, 0}, "", false, "document", "application/octet-stream"},
	}
	for _, c := range cases {
		a, err := prepare(c.data, c.name, "", "", c.sendAs, c.voice)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if a.Kind != c.kind || !strings.HasPrefix(a.Mime, c.mime) {
			t.Errorf("%s (send_as %q voice %v): got %s %s, want %s %s", c.name, c.sendAs, c.voice, a.Kind, a.Mime, c.kind, c.mime)
		}
		if len(a.SHA256) != 64 || a.FileName != c.name {
			t.Errorf("%s: sha %q name %q", c.name, a.SHA256, a.FileName)
		}
	}
	a, _ := prepare(testJPEG(t, 300, 200), "site.jpg", "", "", "", false)
	if a.Width != 300 || a.Height != 200 || len(a.Thumb) == 0 {
		t.Fatalf("photo details: %dx%d thumb %d", a.Width, a.Height, len(a.Thumb))
	}
	if th, _, err := image.DecodeConfig(bytes.NewReader(a.Thumb)); err != nil || th.Width != 72 || th.Height != 48 {
		t.Fatalf("thumbnail %+v %v", th, err)
	}
	if a, _ := prepare(testOpus(7), "memo.ogg", "", "", "", true); a.Seconds != 7 {
		t.Fatalf("voice note length %d", a.Seconds)
	}
	if _, err := prepare([]byte("%PDF-1.4"), "quote.pdf", "", "", "", true); err == nil {
		t.Fatal("a PDF cannot be a voice note")
	}
	if _, err := prepare([]byte("x"), "a.txt", "", "", "inline", false); err == nil {
		t.Fatal("unknown send_as accepted")
	}
	big := append(testJPEG(t, 10, 10), make([]byte, MaxImageBytes)...)
	if _, err := prepare(big, "huge.jpg", "", "", "", false); err == nil || !strings.Contains(err.Error(), "send_as document") {
		t.Fatalf("oversized photo: %v", err)
	}
	if a, err := prepare(big, "huge.jpg", "", "", "document", false); err != nil || a.Kind != "document" {
		t.Fatalf("oversized photo as document: %v", err)
	}
	if _, err := prepare([]byte("RIFF"), "s.webp", "sticker", "image/webp", "", false); err == nil {
		t.Fatal("stickers are not sent")
	}
	// Forwarding keeps the log's kind: a voice note stays a voice note.
	if a, _ := prepare(testOpus(3), "x.ogg", "voice", "audio/ogg; codecs=opus", "", true); a.Kind != "voice" {
		t.Fatalf("forwarded voice note: %s", a.Kind)
	}
}

func TestOutboxFolderSafety(t *testing.T) {
	dir := t.TempDir()
	put := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	put("quote.pdf", []byte("%PDF-1.4\nquote\n"))
	put("site.jpg", testJPEG(t, 50, 50))
	put(".hidden.pdf", []byte("%PDF-1.4"))
	put("empty.txt", nil)
	secret := filepath.Join(t.TempDir(), "session.db")
	if err := os.WriteFile(secret, []byte("keys"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "link.pdf")); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(t.TempDir(), "orig.txt")
	if err := os.WriteFile(hard, []byte("hard"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(hard, filepath.Join(dir, "hard.txt")); err != nil {
		t.Skip("hard links not possible across these temp folders:", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}

	files, err := ListOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]OutboxFile{}
	for _, f := range files {
		by[f.Name] = f
	}
	if _, ok := by[".hidden.pdf"]; ok {
		t.Fatal("hidden files are listed")
	}
	if _, ok := by["sub"]; ok {
		t.Fatal("folders are listed")
	}
	if f := by["quote.pdf"]; f.SendsAs != "document" || len(f.Fingerprint) != FingerprintLen || f.Problem != "" {
		t.Fatalf("quote.pdf: %+v", f)
	}
	if f := by["site.jpg"]; f.SendsAs != "image" {
		t.Fatalf("site.jpg: %+v", f)
	}
	for name, want := range map[string]string{"link.pdf": "link", "hard.txt": "hard link", "empty.txt": "empty"} {
		if f := by[name]; !strings.Contains(f.Problem, want) || f.Fingerprint != "" {
			t.Errorf("%s: %+v", name, f)
		}
	}

	fp := by["quote.pdf"].Fingerprint
	if a, err := LoadOutboxFile(dir, "quote.pdf", strings.ToUpper(fp), "", false); err != nil || a.Kind != "document" {
		t.Fatalf("load: %v", err)
	}
	for _, name := range []string{"../quote.pdf", "/etc/passwd", "sub/x", ".hidden.pdf", "link.pdf", "hard.txt", "missing.pdf"} {
		if _, err := LoadOutboxFile(dir, name, fp, "", false); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := LoadOutboxFile(dir, "quote.pdf", "", "", false); err == nil || !strings.Contains(err.Error(), "file_fingerprint") {
		t.Fatalf("no fingerprint: %v", err)
	}
	put("quote.pdf", []byte("%PDF-1.4\nswapped\n"))
	if _, err := LoadOutboxFile(dir, "quote.pdf", fp, "", false); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("a changed file must be refused: %v", err)
	}
	if _, err := ListOutbox(filepath.Join(dir, "nope")); err == nil {
		t.Fatal("missing folder")
	}
	if _, err := LoadOutboxFile("", "quote.pdf", fp, "", false); err == nil {
		t.Fatal("no folder configured")
	}
}

func TestForwardStaysInMediaFolders(t *testing.T) {
	data := t.TempDir()
	media := filepath.Join(data, "media", "work", "image", "2026-12")
	if err := os.MkdirAll(media, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(media, "P1.jpg")
	if err := os.WriteFile(p, testJPEG(t, 20, 20), 0o600); err != nil {
		t.Fatal(err)
	}
	if a, err := LoadForward(data, p, "image", "image/jpeg", "", ""); err != nil || a.Kind != "image" {
		t.Fatalf("forward: %v", err)
	}
	for _, bad := range []string{filepath.Join(data, "session", "x.db"), filepath.Join(data, "media", "..", "db", "bridge.db"), "/etc/passwd", ""} {
		if _, err := LoadForward(data, bad, "document", "", "", ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func fileRig(t *testing.T) (*rig, string) {
	r := newRig(t)
	r.s.OutboxDir = t.TempDir()
	r.s.DataDir = t.TempDir()
	return r, r.s.OutboxDir
}

func TestSendFileFromOutbox(t *testing.T) {
	r, dir := fileRig(t)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(dir, "site.jpg"), testJPEG(t, 120, 80), 0o640); err != nil {
		t.Fatal(err)
	}
	files, _ := ListOutbox(dir)
	req := Request{Account: "work", ChatJID: "900@lid", ChatName: "Alex Rivera", Text: "Today's progress",
		File: "site.jpg", FileFingerprint: files[0].Fingerprint, ReplyTo: "in1"}
	res := r.s.Send(ctx, req)
	if res.Status != "sent" || res.FileKind != "image" {
		t.Fatalf("got %+v", res)
	}
	o := r.tr.sent[0]
	if o.File == nil || o.File.Kind != "image" || o.Text != "Today's progress" || o.QuoteID != "in1" || o.Quote == nil {
		t.Fatalf("outgoing %+v", o)
	}
	msgs, err := r.st.Messages(ctx, logstore.MessageQuery{Accounts: []string{"work"}, ChatJID: "900@lid", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var logged *logstore.LoggedMessage
	for i := range msgs {
		if msgs[i].MsgID == res.MsgID {
			logged = &msgs[i]
		}
	}
	if logged == nil || logged.Kind != "image" || logged.Body != "Today's progress" || !logged.FromMe {
		t.Fatalf("logged %+v", logged)
	}
	w, status, ok, err := r.st.MediaWorkFor(ctx, "work", "900@lid", res.MsgID)
	if err != nil || !ok || status != "saved" || !strings.HasPrefix(w.Path, filepath.Join(r.s.DataDir, "media", "work", "sent")) {
		t.Fatalf("sent copy: %+v %q %v %v", w, status, ok, err)
	}
	if b, err := os.ReadFile(w.Path); err != nil || len(b) != len(o.File.Data) {
		t.Fatalf("sent copy content: %v", err)
	}
	out, _ := r.st.RecentOutbox(ctx, 1)
	if out[0].FileKind != "image" || out[0].FileSize != int64(len(o.File.Data)) {
		t.Fatalf("outbox %+v", out[0])
	}
	// The same file with the same caption is a double send; a new caption is not.
	if res := r.s.Send(ctx, req); res.Status != "refused" || !strings.Contains(res.Detail, "already went") {
		t.Fatalf("double send: %+v", res)
	}
	req.Text = "Corrected caption"
	if res := r.s.Send(ctx, req); res.Status != "sent" {
		t.Fatalf("new caption: %+v", res)
	}
	// The usual checks still apply to files.
	bad := req
	bad.ChatName = "Someone else"
	if res := r.s.Send(ctx, bad); res.Status != "refused" || !strings.Contains(res.Detail, "does not match") {
		t.Fatalf("name check: %+v", res)
	}
	bad = req
	bad.Text = "Progress \u2014 today"
	if res := r.s.Send(ctx, bad); res.Status != "refused" || !strings.Contains(res.Detail, "em dash") {
		t.Fatalf("em dash in caption: %+v", res)
	}
	bad = req
	bad.FileFingerprint = "000000000000"
	if res := r.s.Send(ctx, bad); res.Status != "refused" || !strings.Contains(res.Detail, "changed") {
		t.Fatalf("fingerprint: %+v", res)
	}
	bad = req
	bad.Forward = &ForwardRef{Account: "work", ChatJID: "900@lid", MsgID: "in1"}
	if res := r.s.Send(ctx, bad); res.Status != "refused" || !strings.Contains(res.Detail, "not both") {
		t.Fatalf("both sources: %+v", res)
	}
	_ = r.st.SetSending(ctx, false)
	if res := r.s.Send(ctx, req); res.Status != "refused" || !strings.Contains(res.Detail, "switched off") {
		t.Fatalf("switch: %+v", res)
	}
	if len(r.tr.sent) != 2 {
		t.Fatalf("transport got %d sends, want 2", len(r.tr.sent))
	}
}

func TestSendAudioRules(t *testing.T) {
	r, dir := fileRig(t)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(dir, "memo.ogg"), testOpus(4), 0o640); err != nil {
		t.Fatal(err)
	}
	files, _ := ListOutbox(dir)
	req := Request{Account: "work", ChatJID: "900@lid", ChatName: "Alex Rivera", File: "memo.ogg", FileFingerprint: files[0].Fingerprint, VoiceNote: true, Text: "listen"}
	if res := r.s.Send(ctx, req); res.Status != "refused" || !strings.Contains(res.Detail, "caption") {
		t.Fatalf("caption on a voice note: %+v", res)
	}
	req.Text = ""
	if res := r.s.Send(ctx, req); res.Status != "sent" || res.FileKind != "voice" || r.tr.sent[0].File.Seconds != 4 {
		t.Fatalf("voice note: %+v", res)
	}
}

func TestForwardFromLog(t *testing.T) {
	r, _ := fileRig(t)
	ctx := context.Background()
	p := filepath.Join(r.s.DataDir, "media", "personal", "document", "2026-12", "P1.pdf")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("%PDF-1.4\ndrawings\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, m := range []logstore.Message{
		{Account: "personal", ChatJID: "901@lid", MsgID: "D1", TS: 1, Kind: "document", Mime: "application/pdf", FileName: "Drawings L2.pdf",
			MediaPath: p, MediaStatus: "saved", Source: "live"},
		{Account: "personal", ChatJID: "901@lid", MsgID: "D2", TS: 2, Kind: "document", MediaStatus: "failed: 410", Source: "live"},
	} {
		m := m
		if _, err := r.st.UpsertMessage(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	req := Request{Account: "work", ChatJID: "120363@g.us", ChatName: "Site team", Text: "Drawings for level 2",
		Forward: &ForwardRef{Account: "personal", ChatJID: "901@lid", MsgID: "D1"}}
	res := r.s.Send(ctx, req)
	if res.Status != "sent" || res.FileKind != "document" {
		t.Fatalf("forward: %+v", res)
	}
	if f := r.tr.sent[0].File; f.FileName != "Drawings L2.pdf" || f.Mime != "application/pdf" {
		t.Fatalf("forwarded file %+v", f)
	}
	for id, want := range map[string]string{"D2": "not saved", "nope": "not in the log", "in1": "not in the log"} {
		req.Forward = &ForwardRef{Account: "personal", ChatJID: "901@lid", MsgID: id}
		if id == "in1" {
			req.Forward = &ForwardRef{Account: "work", ChatJID: "900@lid", MsgID: id}
		}
		if res := r.s.Send(ctx, req); res.Status != "refused" || !strings.Contains(res.Detail, want) {
			t.Errorf("%s: %+v", id, res)
		}
	}
	req.Forward = &ForwardRef{Account: "other", ChatJID: "901@lid", MsgID: "D1"}
	if res := r.s.Send(ctx, req); res.Status != "refused" {
		t.Fatalf("unknown account: %+v", res)
	}
}

func TestSocketListsFiles(t *testing.T) {
	r, dir := fileRig(t)
	if err := os.WriteFile(filepath.Join(dir, "quote.pdf"), []byte("%PDF-1.4\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "send.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = Serve(ctx, sock, r.s, nil) }()
	var res Result
	var err error
	for i := 0; i < 50; i++ {
		if res, err = Call(ctx, sock, Request{Op: "files"}); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || res.Status != "ok" || len(res.Files) != 1 || res.Files[0].Name != "quote.pdf" {
		t.Fatalf("list over the socket: %+v %v", res, err)
	}
	if res, err := Call(ctx, sock, Request{Op: "delete"}); err != nil || res.Status != "refused" {
		t.Fatalf("unknown op: %+v %v", res, err)
	}
	if len(r.tr.sent) != 0 {
		t.Fatal("listing sent something")
	}
}
