package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wabridge/internal/media"
	logstore "wabridge/internal/store"
)

func setupMedia(t *testing.T) (*httptest.Server, string, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge.db")
	w, err := logstore.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, m := range []logstore.Message{
		{Account: "work", ChatJID: "901@lid", MsgID: "v1", SenderName: "Sara", TS: now - 500, Kind: "voice", Mime: "audio/ogg", MediaPath: "/x/v1.ogg", MediaStatus: "saved", Source: "live"},
		{Account: "work", ChatJID: "901@lid", MsgID: "p1", SenderName: "Sara", TS: now - 400, Kind: "image", Body: "the crack", Mime: "image/jpeg", MediaPath: "/x/p1.jpg", MediaStatus: "saved", Source: "live"},
		{Account: "work", ChatJID: "901@lid", MsgID: "d1", SenderName: "Sara", TS: now - 300, Kind: "document", FileName: "contract.pdf", Mime: "application/pdf", MediaPath: "/x/d1.pdf", MediaStatus: "saved", Source: "live"},
		{Account: "work", ChatJID: "901@lid", MsgID: "n1", SenderName: "Sara", TS: now - 200, Kind: "video", Mime: "video/mp4", MediaPath: "/x/n1.mp4", MediaStatus: "saved", Source: "live"},
		{Account: "work", ChatJID: "901@lid", MsgID: "x1", SenderName: "Sara", TS: now - 100, Kind: "audio", Mime: "audio/mpeg", MediaStatus: "failed: download failed with status code 410", Source: "history"},
	} {
		m := m
		if _, err := w.UpsertMessage(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	derived := media.DerivedDir(dir)
	os.MkdirAll(filepath.Join(derived, "k1"), 0o700)
	os.MkdirAll(media.RequestDir(dir), 0o700)
	os.WriteFile(filepath.Join(derived, "k1", "preview.jpg"), []byte("\xff\xd8\xff fake jpeg"), 0o600)
	os.WriteFile(filepath.Join(dir, "secret.jpg"), []byte("outside"), 0o600)
	long := strings.Repeat("clause ", 6000) + "penalty"
	for _, r := range []logstore.MediaText{
		{Account: "work", ChatJID: "901@lid", MsgID: "v1", Status: "done", TextKind: "transcript", Text: "the scaffolding comes down on Sunday", Language: "en", DurationS: 7},
		{Account: "work", ChatJID: "901@lid", MsgID: "p1", Status: "done", Previews: []string{"k1/preview.jpg", "../secret.jpg", "/etc/passwd"}},
		{Account: "work", ChatJID: "901@lid", MsgID: "d1", Status: "done", TextKind: "text", Text: long, Pages: 12},
	} {
		if err := w.SaveMediaText(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	ro, err := logstore.OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.Close() })
	tok, _, _ := NewToken()
	srv := &Server{Store: ro, TokenHash: sha256.Sum256([]byte(tok)), Log: log.New(io.Discard, "", 0), DataDir: dir}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, tok, dir
}

func mediaCall(t *testing.T, ts *httptest.Server, tok, args string) ([]map[string]any, bool) {
	t.Helper()
	_, out := call(t, ts, tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"whatsapp_media","arguments":`+args+`}}`)
	res, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("%v", out)
	}
	var blocks []map[string]any
	for _, b := range res["content"].([]any) {
		blocks = append(blocks, b.(map[string]any))
	}
	return blocks, res["isError"] == true
}

func TestMediaTools(t *testing.T) {
	ts, tok, dir := setupMedia(t)

	// Transcripts show up with the messages and in search.
	text, _ := toolCall(t, ts, tok, "whatsapp_chat_history", `{"account":"work","chat":"901@lid"}`)
	if !strings.Contains(text, `"transcript": "the scaffolding comes down on Sunday"`) || !strings.Contains(text, `"attachment": "not saved"`) {
		t.Fatalf("history: %s", text)
	}
	text, _ = toolCall(t, ts, tok, "whatsapp_search", `{"query":"scaffolding sunday"}`)
	if !strings.Contains(text, `"count": 1`) || !strings.Contains(text, `"id": "v1"`) {
		t.Fatalf("search transcript: %s", text)
	}
	text, _ = toolCall(t, ts, tok, "whatsapp_search", `{"query":"penalty"}`)
	if !strings.Contains(text, `"id": "d1"`) {
		t.Fatalf("search document: %s", text)
	}

	// The listing.
	text, _ = toolCall(t, ts, tok, "whatsapp_list_media", `{"account":"work","kind":"document"}`)
	if !strings.Contains(text, `"file": "contract.pdf"`) || !strings.Contains(text, `"pages": 12`) || strings.Contains(text, `"v1"`) {
		t.Fatalf("list: %s", text)
	}
	text, _ = toolCall(t, ts, tok, "whatsapp_list_media", `{}`)
	if !strings.Contains(text, `"count": 5`) || !strings.Contains(text, `"transcript_start"`) {
		t.Fatalf("list all: %s", text)
	}

	// A photo comes back as a picture; previews outside the derived folder are never read.
	blocks, isErr := mediaCall(t, ts, tok, `{"account":"work","chat":"901@lid","id":"p1"}`)
	if isErr || len(blocks) != 2 || blocks[1]["type"] != "image" || blocks[1]["mimeType"] != "image/jpeg" {
		t.Fatalf("photo: %v", blocks)
	}
	if b, _ := base64.StdEncoding.DecodeString(blocks[1]["data"].(string)); string(b) != "\xff\xd8\xff fake jpeg" {
		t.Fatal("wrong picture")
	}
	if blocks, _ = mediaCall(t, ts, tok, `{"account":"work","chat":"901@lid","id":"p1","pictures":false}`); len(blocks) != 1 {
		t.Fatal("pictures:false still sent pictures")
	}

	// Long document text comes in parts.
	blocks, _ = mediaCall(t, ts, tok, `{"account":"work","chat":"901@lid","id":"d1"}`)
	first := blocks[0]["text"].(string)
	if !strings.Contains(first, `"next_offset": 30000`) || strings.Contains(first, "penalty") {
		t.Fatalf("doc part 1: %.300s", first)
	}
	blocks, _ = mediaCall(t, ts, tok, `{"account":"work","chat":"901@lid","id":"d1","offset":30000}`)
	if s := blocks[0]["text"].(string); !strings.Contains(s, "penalty") || strings.Contains(s, "next_offset") {
		t.Fatalf("doc part 2: %.300s", s)
	}

	// Not handled yet: a request goes to the worker and the answer says so.
	blocks, _ = mediaCall(t, ts, tok, `{"account":"work","chat":"901@lid","id":"n1","wait_seconds":0}`)
	if s := blocks[0]["text"].(string); !strings.Contains(s, `"handled": "not yet"`) {
		t.Fatalf("pending: %s", s)
	}
	req := filepath.Join(media.RequestDir(dir), media.Key("work", "901@lid", "n1")+".req")
	if _, err := os.Stat(req); err != nil {
		t.Fatalf("no request file: %v", err)
	}

	// Expired on WhatsApp's servers: explained, no request.
	blocks, _ = mediaCall(t, ts, tok, `{"account":"work","chat":"901@lid","id":"x1","wait_seconds":0}`)
	if s := blocks[0]["text"].(string); !strings.Contains(s, "no longer on WhatsApp") {
		t.Fatalf("expired: %s", s)
	}

	// Errors: wrong chat, wrong account, text message id.
	for _, args := range []string{
		`{"account":"work","chat":"900@lid","id":"p1"}`,
		`{"account":"personal","chat":"901@lid","id":"p1"}`,
		`{"account":"other","chat":"901@lid","id":"p1"}`,
	} {
		if _, isErr := mediaCall(t, ts, tok, args); !isErr {
			t.Fatalf("%s should fail", args)
		}
	}
}
