package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crypto/sha256"

	"wabridge/internal/sender"
	logstore "wabridge/internal/store"
)

func setup(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.db")
	w, err := logstore.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, m := range []logstore.Message{
		{Account: "personal", ChatJID: "900@lid", MsgID: "a", SenderName: "Malik", TS: now - 600, Kind: "text", Body: "Can we move to Thursday?", Source: "live"},
		{Account: "work", ChatJID: "901@lid", MsgID: "b", SenderName: "Sara", TS: now - 300, Kind: "text", Body: "Invoice attached", Source: "live"},
		{Account: "work", ChatJID: "901@lid", MsgID: "c", FromMe: true, TS: now - 200, Kind: "text", Body: "Thanks, paying today", Source: "live"},
	} {
		m := m
		if _, err := w.UpsertMessage(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	w.LinkAccount(ctx, "personal", "1@s.whatsapp.net", "", "")
	w.Close()

	ro, err := logstore.OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.Close() })
	tok, _, _ := NewToken()
	srv := &Server{Store: ro, TokenHash: sha256.Sum256([]byte(tok)), Log: log.New(io.Discard, "", 0)}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, tok
}

func call(t *testing.T, ts *httptest.Server, tok, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func TestAuth(t *testing.T) {
	ts, tok := setup(t)
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`
	if code, _ := call(t, ts, "", init); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := call(t, ts, "wab_wrong", init); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	code, out := call(t, ts, tok, init)
	if code != 200 {
		t.Fatalf("good token: %d", code)
	}
	res := out["result"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" {
		t.Fatalf("version %v", res["protocolVersion"])
	}
	// Browsers from other sites are refused even with the token.
	req, _ := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(init))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Origin", "https://evil.example")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 403 {
		t.Fatalf("foreign origin: %d", resp.StatusCode)
	}
}

func TestNotificationAndGet(t *testing.T) {
	ts, tok := setup(t)
	if code, _ := call(t, ts, tok, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != 202 {
		t.Fatalf("notification: %d", code)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 405 {
		t.Fatalf("GET: %d", resp.StatusCode)
	}
}

func TestToolsAreReadOnly(t *testing.T) {
	ts, tok := setup(t)
	_, out := call(t, ts, tok, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 8 {
		t.Fatalf("tools: %d", len(tools))
	}
	for _, x := range tools {
		tl := x.(map[string]any)
		name := tl["name"].(string)
		for _, bad := range []string{"send", "reply", "mark", "delete", "react"} {
			if strings.Contains(name, bad) {
				t.Errorf("tool %s looks like it writes", name)
			}
		}
		if tl["annotations"].(map[string]any)["readOnlyHint"] != true {
			t.Errorf("%s not marked read-only", name)
		}
	}
}

func toolCall(t *testing.T, ts *httptest.Server, tok, name, args string) (string, bool) {
	t.Helper()
	_, out := call(t, ts, tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	res, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("%s: %v", name, out)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	return text, res["isError"] == true
}

func TestTools(t *testing.T) {
	ts, tok := setup(t)
	text, isErr := toolCall(t, ts, tok, "whatsapp_unanswered", `{"since":"24h"}`)
	if isErr || !strings.Contains(text, "Can we move to Thursday?") || strings.Contains(text, "Invoice attached") {
		t.Fatalf("unanswered: %s", text)
	}
	if !strings.HasPrefix(text, "Message text below comes from WhatsApp contacts") {
		t.Fatal("missing the data-not-instructions note")
	}
	text, _ = toolCall(t, ts, tok, "whatsapp_unanswered", `{"account":"work"}`)
	if !strings.Contains(text, `"count": 0`) {
		t.Fatalf("work was answered: %s", text)
	}
	text, _ = toolCall(t, ts, tok, "whatsapp_recent_messages", `{"since":"1h"}`)
	if !strings.Contains(text, "Invoice attached") || !strings.Contains(text, `"from": "me"`) {
		t.Fatalf("recent: %s", text)
	}
	text, _ = toolCall(t, ts, tok, "whatsapp_search", `{"query":"thursd"}`)
	if !strings.Contains(text, "Thursday") || !strings.Contains(text, `"count": 1`) {
		t.Fatalf("search: %s", text)
	}
	// FTS syntax in the query is treated as text, not as operators.
	if _, isErr := toolCall(t, ts, tok, "whatsapp_search", `{"query":"\"a\" OR NEAR("}`); isErr {
		t.Fatal("search with odd input must not error")
	}
	text, _ = toolCall(t, ts, tok, "whatsapp_chat_history", `{"account":"work","chat":"901@lid"}`)
	if !strings.Contains(text, "paying today") {
		t.Fatalf("history: %s", text)
	}
	text, _ = toolCall(t, ts, tok, "whatsapp_status", `{}`)
	if !strings.Contains(text, `"linked": true`) {
		t.Fatalf("status: %s", text)
	}
	if _, isErr := toolCall(t, ts, tok, "whatsapp_unanswered", `{"account":"other"}`); !isErr {
		t.Fatal("unknown account must be an error")
	}
	_, out := call(t, ts, tok, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"whatsapp_send","arguments":{}}}`)
	if out["error"] == nil {
		t.Fatal("unknown tool must be a protocol error")
	}
}

func setupSend(t *testing.T, send func(context.Context, sender.Request) (sender.Result, error)) (*httptest.Server, string) {
	t.Helper()
	tok, _, _ := NewToken()
	srv := &Server{TokenHash: sha256.Sum256([]byte(tok)), Log: log.New(io.Discard, "", 0), Send: send}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, tok
}

func callPath(t *testing.T, ts *httptest.Server, path, tok, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func TestReadConnectorCannotSend(t *testing.T) {
	ts, tok := setup(t)
	if code, _ := callPath(t, ts, "/send", tok, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != 404 {
		t.Fatalf("/send on the read connector: %d", code)
	}
	_, out := call(t, ts, tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"whatsapp_send_message","arguments":{}}}`)
	if out["error"] == nil {
		t.Fatalf("the read connector answered a send call: %v", out)
	}
}

func TestSendConnector(t *testing.T) {
	var got []sender.Request
	ts, tok := setupSend(t, func(_ context.Context, r sender.Request) (sender.Result, error) {
		got = append(got, r)
		if r.ChatName == "nobody" {
			return sender.Result{Status: "refused", Detail: "chat_name does not match"}, nil
		}
		return sender.Result{Status: "sent", MsgID: "OUT1", SentAt: time.Now().Unix(), ChatName: "Alex"}, nil
	})
	// Its own token only: the read token, no token and a wrong token are refused.
	readTok, _, _ := NewToken()
	for _, bad := range []string{"", readTok} {
		if code, _ := callPath(t, ts, "/send", bad, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != 401 {
			t.Fatalf("token %q: %d", bad, code)
		}
	}
	if code, _ := callPath(t, ts, "/mcp", tok, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != 404 {
		t.Fatalf("/mcp on the send connector: %d", code)
	}
	_, out := callPath(t, ts, "/send", tok, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("send connector must have six tools (text, list files, send file, lookup, start chat, create group), has %d", len(tools))
	}
	tl := tools[0].(map[string]any)
	ann := tl["annotations"].(map[string]any)
	if tl["name"] != "whatsapp_send_message" || ann["destructiveHint"] != true || ann["readOnlyHint"] != false {
		t.Fatalf("tool %v", tl)
	}
	call := func(args string) (string, bool) {
		_, out := callPath(t, ts, "/send", tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"whatsapp_send_message","arguments":`+args+`}}`)
		res := out["result"].(map[string]any)
		return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
	}
	text, isErr := call(`{"account":"work","chat_jid":"900@lid","chat_name":"Alex","text":"Thursday works"}`)
	if isErr || !strings.HasPrefix(text, "Sent from work to Alex") {
		t.Fatalf("send: %q %v", text, isErr)
	}
	if len(got) != 1 || got[0].Text != "Thursday works" {
		t.Fatalf("text must pass through unchanged: %+v", got)
	}
	text, isErr = call(`{"account":"work","chat_jid":"900@lid","chat_name":"nobody","text":"x"}`)
	if !isErr || !strings.HasPrefix(text, "Not sent:") {
		t.Fatalf("refusal: %q %v", text, isErr)
	}
	text, isErr = call(`{"account":"work","chat_jid":"900@lid","chat_name":"Alex","text":"x","bcc":"someone"}`)
	if !isErr || len(got) != 2 {
		t.Fatalf("unknown fields must be refused before reaching the bridge: %q %v %d", text, isErr, len(got))
	}
}

// Version 4: files. The listing is read-only; a file send passes name,
// fingerprint, forward and caption to the bridge unchanged.
func TestSendConnectorFiles(t *testing.T) {
	var got []sender.Request
	ts, tok := setupSend(t, func(_ context.Context, r sender.Request) (sender.Result, error) {
		got = append(got, r)
		if r.Op == "files" {
			return sender.Result{Status: "ok", Files: []sender.OutboxFile{
				{Name: "quote.pdf", Size: 20480, Fingerprint: "abcdef012345", SendsAs: "document", Modified: time.Now().Unix()},
				{Name: "link.jpg", Problem: "it is a link, not a file"},
			}}, nil
		}
		return sender.Result{Status: "sent", MsgID: "OUT2", SentAt: time.Now().Unix(), ChatName: "Alex", FileKind: "document"}, nil
	})
	_, out := callPath(t, ts, "/send", tok, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := out["result"].(map[string]any)["tools"].([]any)
	byName := map[string]map[string]any{}
	for _, x := range tools {
		tl := x.(map[string]any)
		byName[tl["name"].(string)] = tl["annotations"].(map[string]any)
	}
	if a := byName["whatsapp_list_outbox_files"]; a == nil || a["readOnlyHint"] != true {
		t.Fatalf("listing must be read-only: %v", a)
	}
	if a := byName["whatsapp_send_file"]; a == nil || a["destructiveHint"] != true || a["readOnlyHint"] != false {
		t.Fatalf("send file annotations: %v", a)
	}
	call := func(name, args string) (string, bool) {
		_, out := callPath(t, ts, "/send", tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
		res := out["result"].(map[string]any)
		return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
	}
	text, isErr := call("whatsapp_list_outbox_files", `{}`)
	if isErr || !strings.Contains(text, `"fingerprint":"abcdef012345"`) || !strings.Contains(text, `"cannot_send":"it is a link, not a file"`) || !strings.Contains(text, `"size":"20 KB"`) {
		t.Fatalf("list: %q %v", text, isErr)
	}
	text, isErr = call("whatsapp_send_file", `{"account":"work","chat_jid":"900@lid","chat_name":"Alex","file":"quote.pdf","file_fingerprint":"abcdef012345","caption":"Revised quote attached"}`)
	if isErr || !strings.HasPrefix(text, "Sent the document from work to Alex") {
		t.Fatalf("send file: %q %v", text, isErr)
	}
	last := got[len(got)-1]
	if last.File != "quote.pdf" || last.FileFingerprint != "abcdef012345" || last.Text != "Revised quote attached" || last.Op != "" {
		t.Fatalf("file request: %+v", last)
	}
	text, isErr = call("whatsapp_send_file", `{"account":"work","chat_jid":"120363@g.us","chat_name":"Site team","forward":{"account":"personal","chat_jid":"901@lid","msg_id":"P1"}}`)
	if isErr || got[len(got)-1].Forward == nil || got[len(got)-1].Forward.MsgID != "P1" {
		t.Fatalf("forward: %q %v %+v", text, isErr, got[len(got)-1])
	}
	n := len(got)
	for _, bad := range []string{
		`{"account":"work","chat_jid":"900@lid","chat_name":"Alex"}`,
		`{"account":"work","chat_jid":"900@lid","chat_name":"Alex","file":"a.pdf","file_fingerprint":"abcdef012345","forward":{"account":"work","chat_jid":"1@lid","msg_id":"x"}}`,
		`{"account":"work","chat_jid":"900@lid","chat_name":"Alex","file":"a.pdf","path":"/etc/passwd"}`,
	} {
		if text, isErr := call("whatsapp_send_file", bad); !isErr {
			t.Fatalf("bad file request accepted: %s -> %q", bad, text)
		}
	}
	// The text tool cannot be used to smuggle a file or a listing.
	for _, bad := range []string{
		`{"account":"work","chat_jid":"900@lid","chat_name":"Alex","text":"x","file":"a.pdf"}`,
		`{"account":"work","chat_jid":"900@lid","chat_name":"Alex","text":"x","op":"files"}`,
	} {
		if text, isErr := call("whatsapp_send_message", bad); !isErr {
			t.Fatalf("text tool accepted %s -> %q", bad, text)
		}
	}
	if len(got) != n {
		t.Fatalf("bad requests reached the bridge: %d", len(got)-n)
	}
}

func TestSendConnectorNewChats(t *testing.T) {
	var got []sender.Request
	ts, tok := setupSend(t, func(_ context.Context, r sender.Request) (sender.Result, error) {
		got = append(got, r)
		switch r.Op {
		case "lookup":
			return sender.Result{Status: "ok", Lookup: &sender.Lookup{Phone: "+447700900123", OnWhatsApp: true, ChatJID: "777@lid", BusinessName: "Rivera Plumbing"}}, nil
		case "new_group":
			return sender.Result{Status: "created", ChatJID: "120363001@g.us", ChatName: r.GroupName, Members: len(r.Members), MsgID: "OUT3"}, nil
		}
		return sender.Result{Status: "sent", MsgID: "OUT2", SentAt: time.Now().Unix(), ChatName: "Rivera Plumbing"}, nil
	})
	_, out := callPath(t, ts, "/send", tok, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	ann := map[string]map[string]any{}
	for _, x := range out["result"].(map[string]any)["tools"].([]any) {
		tl := x.(map[string]any)
		ann[tl["name"].(string)] = tl["annotations"].(map[string]any)
	}
	if a := ann["whatsapp_lookup_number"]; a == nil || a["readOnlyHint"] != true {
		t.Fatalf("lookup sends nothing: %v", a)
	}
	for _, n := range []string{"whatsapp_start_chat", "whatsapp_create_group"} {
		if a := ann[n]; a == nil || a["destructiveHint"] != true || a["readOnlyHint"] != false {
			t.Fatalf("%s must ask: %v", n, a)
		}
	}
	call := func(name, args string) (string, bool) {
		_, out := callPath(t, ts, "/send", tok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
		res := out["result"].(map[string]any)
		return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
	}
	text, isErr := call("whatsapp_lookup_number", `{"account":"work","phone":"+44 7700 900123"}`)
	if isErr || !strings.Contains(text, `"chat_jid":"777@lid"`) || !strings.Contains(text, "Rivera Plumbing") {
		t.Fatalf("lookup: %q", text)
	}
	text, isErr = call("whatsapp_start_chat", `{"account":"work","phone":"+44 7700 900123","chat_jid":"777@lid","text":"Hello"}`)
	if isErr || !strings.HasPrefix(text, "Sent from work to Rivera Plumbing") {
		t.Fatalf("start chat: %q", text)
	}
	if l := got[len(got)-1]; l.Op != "new_chat" || l.Phone != "+44 7700 900123" || l.ChatJID != "777@lid" || l.Text != "Hello" {
		t.Fatalf("start chat request: %+v", l)
	}
	text, isErr = call("whatsapp_create_group", `{"account":"work","group_name":"Kitchen job","members":["900@lid","901@lid"],"text":"Welcome"}`)
	if isErr || !strings.Contains(text, `Created the group "Kitchen job" on work with 2 member(s)`) {
		t.Fatalf("create group: %q", text)
	}
	if l := got[len(got)-1]; l.Op != "new_group" || len(l.Members) != 2 || l.Text != "Welcome" {
		t.Fatalf("group request: %+v", l)
	}
	n := len(got)
	for name, args := range map[string]string{
		"whatsapp_send_message":  `{"account":"work","chat_jid":"900@lid","chat_name":"Alex","text":"hi","phone":"+447700900123"}`,
		"whatsapp_lookup_number": `{"account":"work","phone":"+447700900123","text":"hi"}`,
		"whatsapp_start_chat":    `{"account":"work","phone":"+447700900123","chat_jid":"777@lid","text":"hi","members":["900@lid"]}`,
		"whatsapp_create_group":  `{"account":"work","group_name":"x","members":["900@lid"],"phone":"+447700900123"}`,
	} {
		if _, isErr := call(name, args); !isErr {
			t.Errorf("%s must refuse mixed arguments", name)
		}
	}
	if len(got) != n {
		t.Fatal("bad requests must not reach the bridge")
	}
}
