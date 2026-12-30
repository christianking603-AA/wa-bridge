package export

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	logstore "wabridge/internal/store"
)

// Made-up exports in both phone formats. Names and numbers are invented.
const androidTxt = "13/03/2019, 09:05 - Messages and calls are end-to-end encrypted. No one outside of this chat can read them.\n" +
	"13/03/2019, 09:06 - Sam Owner: Morning, is the quote ready?\n" +
	"13/03/2019, 09:15 - Alex Rivera: Yes, attached.\n" +
	"Two pages, see the second for options.\n" +
	"13/03/2019, 09:16 - Alex Rivera: DOC-20190313-WA0001.pdf (file attached)\n" +
	"Quote v2\n" +
	"14/03/2019, 18:40 - Alex Rivera: <Media omitted>\n" +
	"14/03/2019, 18:41 - Alex Rivera: PTT-20190314-WA0002.opus (file attached)\n" +
	"02/01/2024, 10:00 - Alex Rivera: Happy new year\n"

const iosTxt = "‎[3/13/19, 9:06:01 AM] Sam Owner: Morning, is the quote ready?\n" +
	"[3/13/19, 9:15:30 AM] Alex Rivera: Yes\n" +
	"‎[3/13/19, 9:16:02 PM] Alex Rivera: ‎<attached: 00000012-PHOTO-2019-03-13-21-16-02.jpg>\n" +
	"[3/14/19, 12:01:00 AM] Alex Rivera: ‎image omitted\n"

func TestParseAndroid(t *testing.T) {
	lines, st, err := Parse([]byte(androidTxt), "", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if st.DateOrder != "dmy" || st.System != 1 || len(lines) != 6 {
		t.Fatalf("order %s, system %d, lines %d", st.DateOrder, st.System, len(lines))
	}
	if lines[1].Body != "Yes, attached.\nTwo pages, see the second for options." {
		t.Fatalf("multi-line message: %q", lines[1].Body)
	}
	if lines[2].Attachment != "DOC-20190313-WA0001.pdf" || lines[2].Body != "Quote v2" {
		t.Fatalf("attachment with caption: %+v", lines[2])
	}
	if !lines[3].Omitted || lines[4].Attachment != "PTT-20190314-WA0002.opus" {
		t.Fatalf("omitted and voice: %+v %+v", lines[3], lines[4])
	}
	if want := time.Date(2019, 3, 13, 9, 6, 0, 0, time.UTC); !lines[0].At.Equal(want) {
		t.Fatalf("time: %v", lines[0].At)
	}
}

func TestParseIPhone(t *testing.T) {
	lines, st, err := Parse([]byte(iosTxt), "", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if st.DateOrder != "mdy" || len(lines) != 4 {
		t.Fatalf("order %s, lines %d", st.DateOrder, len(lines))
	}
	if want := time.Date(2019, 3, 13, 21, 16, 2, 0, time.UTC); !lines[2].At.Equal(want) || lines[2].Attachment != "00000012-PHOTO-2019-03-13-21-16-02.jpg" {
		t.Fatalf("pm and attachment: %+v", lines[2])
	}
	if want := time.Date(2019, 3, 14, 0, 1, 0, 0, time.UTC); !lines[3].At.Equal(want) || !lines[3].Omitted {
		t.Fatalf("12 AM and omitted: %+v", lines[3])
	}
}

func TestAmbiguousDates(t *testing.T) {
	txt := "01/02/2020, 10:00 - Alex Rivera: hi\n03/04/2020, 11:00 - Sam Owner: hello\n"
	if _, _, err := Parse([]byte(txt), "", time.UTC); err == nil || !strings.Contains(err.Error(), "--date-order") {
		t.Fatalf("ambiguous dates must ask for the order: %v", err)
	}
	lines, _, err := Parse([]byte(txt), "mdy", time.UTC)
	if err != nil || lines[0].At.Month() != time.January || lines[0].At.Day() != 2 {
		t.Fatalf("mdy: %v %v", lines, err)
	}
	if _, _, err := Parse([]byte("not an export\n"), "", time.UTC); err == nil {
		t.Fatal("a file that is not an export must be refused")
	}
}

func TestKinds(t *testing.T) {
	for name, want := range map[string]string{
		"PTT-20190314-WA0002.opus": "voice", "00000013-AUDIO-2019-03-13.opus": "voice", "song.mp3": "audio",
		"IMG-20190313-WA0001.jpg": "image", "STK-20190313-WA0003.webp": "sticker", "VID-20190313-WA0004.mp4": "video",
		"x.pdf": "document", "Sam.vcf": "contact",
	} {
		if got := kindOf(name); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

func makeZip(t *testing.T, files map[string]string) []byte {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for n, c := range files {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(c))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestImport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := logstore.Open(ctx, filepath.Join(dir, "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// The bridge itself has this chat from 2024 on.
	live := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	if _, err := st.UpsertMessage(ctx, &logstore.Message{Account: "work", ChatJID: "900@lid", MsgID: "L1", SenderName: "Alex Rivera",
		TS: live, Kind: "text", Body: "hi", Source: "live"}); err != nil {
		t.Fatal(err)
	}
	data := makeZip(t, map[string]string{"WhatsApp Chat with Alex Rivera.txt": androidTxt, "DOC-20190313-WA0001.pdf": "%PDF-1.4 fake"})
	txt, files, err := Read(data)
	if err != nil || !strings.Contains(string(txt), "Happy new year") || files["DOC-20190313-WA0001.pdf"] == nil {
		t.Fatalf("zip: %v", err)
	}
	run := func() Stats {
		lines, stats, err := Parse(txt, "", time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		if err := Import(ctx, st, lines, files, Options{Account: "work", ChatJID: "900@lid", Me: []string{"sam owner"},
			MediaDir: filepath.Join(dir, "media")}, &stats); err != nil {
			t.Fatal(err)
		}
		return stats
	}
	s := run()
	if s.Added != 5 || s.NewerThanLog != 1 || s.AttachmentsKept != 1 || s.AttachmentsGone != 1 {
		t.Fatalf("first import: %+v", s)
	}
	// Importing the same file again adds nothing.
	if s := run(); s.Added != 0 || s.AlreadyThere != 5 || s.AttachmentsKept != 0 {
		t.Fatalf("second import: %+v", s)
	}
	var mine, n int
	var path, status string
	st.DB.QueryRow(`SELECT count(*), coalesce(sum(from_me),0) FROM messages WHERE source = 'export'`).Scan(&n, &mine)
	if n != 5 || mine != 1 {
		t.Fatalf("export rows %d, from me %d", n, mine)
	}
	st.DB.QueryRow(`SELECT media_path, media_status FROM messages WHERE kind = 'document' AND source = 'export'`).Scan(&path, &status)
	if b, err := os.ReadFile(path); err != nil || string(b) != "%PDF-1.4 fake" || status != "saved" {
		t.Fatalf("kept attachment: %q %v %s", b, err, status)
	}
	if !strings.HasPrefix(path, filepath.Join(dir, "media", "work", "export")) {
		t.Fatalf("attachment outside the media folder: %s", path)
	}
	// Exported rows never anchor a history request: the oldest real
	// message is still the live one.
	if o, _ := st.OldestRealMessage(ctx, "work", "900@lid"); o != live {
		t.Fatalf("oldest real message: %d", o)
	}
}
