package safety

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoSendCode is the guarantee: the bridge's code has no call that sends.
func TestNoSendCode(t *testing.T) {
	findings, err := ScanDir(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Errorf("forbidden in version 1 (read-only): %s at %s", f.Method, f.Pos)
	}
}

// TestAuditCatchesViolations is the negative control: an audit that never
// fails proves nothing. Every forbidden method, written into a sabotaged
// file, must be caught.
func TestAuditCatchesViolations(t *testing.T) {
	dir := t.TempDir()
	for _, m := range Forbidden {
		src := "package x\n\nfunc f(cli interface{}) {\n\tc := cli.(*client)\n\tc." + m + "(nil)\n}\n"
		p := filepath.Join(dir, m+".go")
		if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ScanFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 {
			t.Errorf("audit missed a call to %s", m)
		}
	}
}

func TestAuditCatchesMethodValuesStringsAndReflect(t *testing.T) {
	cases := map[string]string{
		"method value":  "package x\nfunc f(c *T) { g := c.SendPresence; _ = g }\n",
		"string name":   "package x\nvar name = \"MarkRead\"\n",
		"reflect":       "package x\nimport \"reflect\"\nvar _ = reflect.TypeOf(1)\n",
		"in comment ok": "package x\n// c.SendMessage is never called here\nfunc f() {}\n",
	}
	dir := t.TempDir()
	for name, src := range cases {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "_")+".go")
		if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ScanFile(p)
		if err != nil {
			t.Fatal(err)
		}
		wantHit := name != "in comment ok"
		if wantHit && len(got) == 0 {
			t.Errorf("%s: audit missed it", name)
		}
		if !wantHit && len(got) != 0 {
			t.Errorf("%s: false positive %v", name, got)
		}
	}
}

// TestNoEmDashes keeps the project rule: no em dash (U+2014) anywhere in
// the project's own files.
func TestNoEmDashes(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "bin" || d.Name() == "build" {
				return filepath.SkipDir
			}
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.ContainsRune(string(b), '\u2014') {
			t.Errorf("em dash found in %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Version 2: the bridge transmits a message from exactly one place.
func TestSendOnlyFromSenderFile(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "sender", "whatsapp.go"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), ".SendMessage("); n != 1 {
		t.Fatalf("internal/sender/whatsapp.go must call SendMessage exactly once, found %d", n)
	}
	if n := strings.Count(string(src), ".Upload("); n != 1 {
		t.Fatalf("internal/sender/whatsapp.go must call Upload exactly once, found %d", n)
	}
	if n := strings.Count(string(src), ".CreateGroup("); n != 1 {
		t.Fatalf("internal/sender/whatsapp.go must call CreateGroup exactly once, found %d", n)
	}
}

// The one peer message is a history request to the owner's own phone and
// nothing else.
func TestPeerMessageIsHistoryRequest(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "bridge", "backfill.go"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), ".SendPeerMessage("); n != 1 {
		t.Fatalf("internal/bridge/backfill.go must call SendPeerMessage exactly once, found %d", n)
	}
	if !strings.Contains(string(src), ".SendPeerMessage(sctx, a.Client.BuildHistorySyncRequest(") {
		t.Fatal("the peer message must be built by BuildHistorySyncRequest in the same call")
	}
}

// The allowance is narrow: one method, once, in one file. Anything else is
// still caught, there and everywhere.
func TestAllowanceIsNarrow(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) string {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package x\n\nfunc f(c *T) {\n"+body+"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := []struct {
		rel, body string
		want      int
	}{
		{"internal/sender/whatsapp.go", "\tc.SendMessage(nil)\n", 0},
		{"internal/sender/whatsapp.go", "\tc.SendMessage(nil)\n\tc.SendMessage(nil)\n", 1},
		{"internal/sender/whatsapp.go", "\tc.SendMessage(nil)\n\tc.MarkRead(nil)\n\tc.SendPresence(nil)\n\tc.SendChatPresence(nil)\n\tc.BuildReaction(nil)\n\tc.BuildEdit(nil)\n\tc.RevokeMessage(nil)\n", 6},
		{"internal/sender/whatsapp.go", "\tc.SendMessage(nil)\n\tc.Upload(nil)\n", 0},
		{"internal/sender/whatsapp.go", "\tc.Upload(nil)\n\tc.Upload(nil)\n", 1},
		{"internal/sender/whatsapp.go", "\tc.UploadReader(nil)\n\tc.UploadNewsletter(nil)\n", 2},
		{"internal/sender/sender.go", "\tc.SendMessage(nil)\n", 1},
		{"internal/sender/files.go", "\tc.Upload(nil)\n", 1},
		{"internal/bridge/whatsapp.go", "\tc.SendMessage(nil)\n", 1},
		{"internal/sender/whatsapp.go", "\tc.CreateGroup(nil)\n", 0},
		{"internal/sender/whatsapp.go", "\tc.CreateGroup(nil)\n\tc.CreateGroup(nil)\n", 1},
		{"internal/sender/whatsapp.go", "\tc.LeaveGroup(nil)\n\tc.UpdateGroupParticipants(nil)\n\tc.SetGroupName(nil)\n", 3},
		{"internal/sender/newchats.go", "\tc.CreateGroup(nil)\n", 1},
		{"internal/bridge/backfill.go", "\tc.SendPeerMessage(nil)\n", 0},
		{"internal/bridge/backfill.go", "\tc.SendPeerMessage(nil)\n\tc.SendPeerMessage(nil)\n", 1},
		{"internal/bridge/backfill.go", "\tc.SendMessage(nil)\n\tc.MarkRead(nil)\n", 2},
		{"internal/bridge/bridge.go", "\tc.SendPeerMessage(nil)\n", 1},
		{"other/internal/sender/whatsapp_extra.go", "\tc.SendMessage(nil)\n", 1},
	}
	for _, c := range cases {
		p := write(c.rel, c.body)
		got, err := ScanFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != c.want {
			t.Errorf("%s with %q: %d findings %v, want %d", c.rel, c.body, len(got), got, c.want)
		}
		os.Remove(p)
	}
}
