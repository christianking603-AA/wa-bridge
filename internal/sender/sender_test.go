package sender

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	logstore "wabridge/internal/store"
)

type fakeTransport struct {
	connected bool
	fail      error
	sent      []Outgoing
	n         int

	directory map[string]Lookup // digits -> what WhatsApp says
	lookups   int
	groups    []fakeGroup
}

type fakeGroup struct {
	Name    string
	Members []string
}

func (f *fakeTransport) Lookup(_ context.Context, _ string, digits string) (Lookup, error) {
	f.lookups++
	if l, ok := f.directory[digits]; ok {
		return l, nil
	}
	return Lookup{Phone: "+" + digits}, nil
}

func (f *fakeTransport) MakeGroup(_ context.Context, _ string, name string, members []string) (string, error) {
	if f.fail != nil {
		return "", f.fail
	}
	f.groups = append(f.groups, fakeGroup{name, members})
	return fmt.Sprintf("12036300%d@g.us", len(f.groups)), nil
}

func (f *fakeTransport) Connected(string) bool { return f.connected }
func (f *fakeTransport) NewMessageID(string) (string, error) {
	f.n++
	return "OUT" + string(rune('A'+f.n-1)), nil
}
func (f *fakeTransport) Send(_ context.Context, o Outgoing) (Sent, error) {
	if f.fail != nil {
		return Sent{}, f.fail
	}
	f.sent = append(f.sent, o)
	return Sent{At: time.Now(), SenderJID: "1@lid"}, nil
}

type rig struct {
	st  *logstore.Store
	tr  *fakeTransport
	s   *Sender
	now time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ctx := context.Background()
	st, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	base := time.Now().Unix()
	for _, m := range []logstore.Message{
		{Account: "work", ChatJID: "900@lid", MsgID: "in1", SenderJID: "900@lid", SenderName: "Alex Rivera", TS: base - 600, Kind: "text", Body: "Thursday 3pm?", Source: "live"},
		{Account: "work", ChatJID: "120363@g.us", MsgID: "g1", ChatName: "Site team", IsGroup: true, SenderName: "Omar", TS: base - 500, Kind: "text", Body: "Update?", Source: "live"},
		{Account: "work", ChatJID: "status@broadcast", MsgID: "s1", TS: base - 400, Kind: "text", Body: "x", Source: "live"},
		{Account: "personal", ChatJID: "901@lid", MsgID: "p1", TS: base - 300, Kind: "text", Body: "hi", Source: "live"},
	} {
		m := m
		if _, err := st.UpsertMessage(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetSending(ctx, true); err != nil {
		t.Fatal(err)
	}
	r := &rig{st: st, tr: &fakeTransport{connected: true}, now: time.Now()}
	r.s = &Sender{Store: st, Transport: r.tr, Policy: DefaultPolicy(), Accounts: []string{"personal", "work"}, Now: func() time.Time { return r.now }}
	return r
}

func ok() Request {
	return Request{Account: "work", ChatJID: "900@lid", ChatName: "alex  RIVERA", Text: "Thursday 3pm works, see you then"}
}

func TestSendLogsAndAnswersTheChat(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	res := r.s.Send(ctx, ok())
	if res.Status != "sent" || res.MsgID == "" || res.ChatName != "Alex Rivera" {
		t.Fatalf("got %+v", res)
	}
	if len(r.tr.sent) != 1 || r.tr.sent[0].Text != ok().Text || r.tr.sent[0].MsgID != res.MsgID {
		t.Fatalf("transport got %+v", r.tr.sent)
	}
	cs, err := r.st.Chat(ctx, "work", "900@lid", false)
	if err != nil || cs == nil || cs.LastOutTS == 0 || cs.Waiting != 0 {
		t.Fatalf("the send should count as the owner's reply: %+v %v", cs, err)
	}
	list, _ := r.st.RecentOutbox(ctx, 5)
	if len(list) != 1 || list[0].Status != "sent" || list[0].MsgID != res.MsgID || list[0].TextLen != len([]rune(ok().Text)) {
		t.Fatalf("outbox %+v", list)
	}
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name string
		edit func(*Request, *rig)
		want string
	}{
		{"switch off", func(_ *Request, r *rig) { r.st.SetSending(context.Background(), false) }, "switched off"},
		{"unknown account", func(q *Request, _ *rig) { q.Account = "other" }, "personal or work"},
		{"empty", func(q *Request, _ *rig) { q.Text = "  " }, "empty"},
		{"too long", func(q *Request, _ *rig) { q.Text = strings.Repeat("a", 4001) }, "limit is 4000"},
		{"em dash", func(q *Request, _ *rig) { q.Text = "yes \u2014 see you" }, "em dash"},
		{"new chat", func(q *Request, _ *rig) { q.ChatJID = "555@lid" }, "not in the work log"},
		{"other account's chat", func(q *Request, _ *rig) { q.ChatJID = "901@lid" }, "not in the work log"},
		{"typed number", func(q *Request, _ *rig) { q.ChatJID = "15550001234" }, "chat id"},
		{"status", func(q *Request, _ *rig) { q.ChatJID = "status@broadcast"; q.ChatName = "status@broadcast" }, "only direct chats and groups"},
		{"wrong name", func(q *Request, _ *rig) { q.ChatName = "Omar" }, "does not match"},
		{"no name", func(q *Request, _ *rig) { q.ChatName = "" }, "does not match"},
		{"reply to other chat", func(q *Request, _ *rig) { q.ReplyTo = "g1" }, "not a message in this chat"},
		{"offline", func(_ *Request, r *rig) { r.tr.connected = false }, "not connected"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			q := ok()
			c.edit(&q, r)
			res := r.s.Send(context.Background(), q)
			if res.Status != "refused" || !strings.Contains(res.Detail, c.want) {
				t.Fatalf("got %+v, want refusal containing %q", res, c.want)
			}
			if len(r.tr.sent) != 0 {
				t.Fatal("a refused request reached the transport")
			}
			list, _ := r.st.RecentOutbox(context.Background(), 5)
			if len(list) != 1 || list[0].Status != "refused" {
				t.Fatalf("refusal not recorded: %+v", list)
			}
			if strings.Contains(list[0].Detail, "see you") {
				t.Fatal("message text leaked into the outbox")
			}
		})
	}
}

func TestGroupAndReply(t *testing.T) {
	r := newRig(t)
	res := r.s.Send(context.Background(), Request{Account: "work", ChatJID: "120363@g.us", ChatName: "Site team", Text: "On it", ReplyTo: "g1"})
	if res.Status != "sent" {
		t.Fatalf("group send: %+v", res)
	}
	o := r.tr.sent[0]
	if o.QuoteID != "g1" || o.Quote == nil || o.Quote.Body != "Update?" {
		t.Fatalf("quote not passed: %+v", o)
	}
	r.s.Policy.AllowGroups = false
	res = r.s.Send(context.Background(), Request{Account: "work", ChatJID: "120363@g.us", ChatName: "Site team", Text: "Second"})
	if res.Status != "refused" {
		t.Fatalf("groups off: %+v", res)
	}
}

func TestNoDoubleSend(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if res := r.s.Send(ctx, ok()); res.Status != "sent" {
		t.Fatal(res)
	}
	if res := r.s.Send(ctx, ok()); res.Status != "refused" || !strings.Contains(res.Detail, "already went") {
		t.Fatalf("duplicate: %+v", res)
	}
	r.now = r.now.Add(11 * time.Minute)
	if res := r.s.Send(ctx, ok()); res.Status != "sent" {
		t.Fatalf("after the window: %+v", res)
	}
}

func TestRateLimits(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	send := func(i int) Result {
		q := ok()
		q.Text = "message " + string(rune('a'+i%26)) + strings.Repeat("!", i/26)
		return r.s.Send(ctx, q)
	}
	for i := 0; i < 10; i++ {
		if res := send(i); res.Status != "sent" {
			t.Fatalf("send %d: %+v", i, res)
		}
	}
	if res := send(10); res.Status != "refused" || !strings.Contains(res.Detail, "10 minutes") {
		t.Fatalf("11th in 10 minutes: %+v", res)
	}
	// Another number has its own limit.
	if res := r.s.Send(ctx, Request{Account: "personal", ChatJID: "901@lid", ChatName: "901", Text: "hello"}); res.Status != "sent" {
		t.Fatalf("personal: %+v", res)
	}
	r.now = r.now.Add(10 * time.Minute)
	i := 11
	for sent := 10; sent < 60; i++ {
		r.now = r.now.Add(2 * time.Minute)
		if res := send(i); res.Status != "sent" {
			t.Fatalf("send %d (%d today): %+v", i, sent, res)
		}
		sent++
	}
	r.now = r.now.Add(2 * time.Minute)
	if res := send(i); res.Status != "refused" || !strings.Contains(res.Detail, "24 hours") {
		t.Fatalf("61st in a day: %+v", res)
	}
}

func TestFailureIsRecordedAndCounted(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.tr.fail = errors.New("timed out")
	res := r.s.Send(ctx, ok())
	if res.Status != "failed" || !strings.Contains(res.Detail, "check the chat") {
		t.Fatalf("got %+v", res)
	}
	list, _ := r.st.RecentOutbox(ctx, 5)
	if list[0].Status != "failed" || list[0].MsgID == "" {
		t.Fatalf("outbox %+v", list)
	}
	n, _ := r.st.CountSends(ctx, "work", 0)
	if n != 1 {
		t.Fatalf("a failed send may have gone out and must count toward the limits: %d", n)
	}
	cs, _ := r.st.Chat(ctx, "work", "900@lid", false)
	if cs.LastOutTS != 0 {
		t.Fatal("a failed send must not count as a reply")
	}
}

func TestNamelessChatAcceptsItsNumber(t *testing.T) {
	r := newRig(t)
	if res := r.s.Send(context.Background(), Request{Account: "personal", ChatJID: "901@lid", ChatName: "901@lid", Text: "hi"}); res.Status != "sent" {
		t.Fatalf("%+v", res)
	}
}

func TestSocketRoundTrip(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "send.sock")
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, path, r.s, nil) }()
	var res Result
	var err error
	for i := 0; i < 50; i++ {
		res, err = Call(ctx, path, ok())
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || res.Status != "sent" {
		t.Fatalf("%+v %v", res, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The owner's own name, which the observer wrote on many direct chats, must never
// pass the name check for someone else's chat.
func TestOwnNameNeverMatches(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.st.AddOwnNames(ctx, "Sam Owner")
	m := logstore.Message{Account: "work", ChatJID: "900@lid", MsgID: "old", ChatName: "Sam Owner", SenderName: "Sam Owner",
		FromMe: true, TS: time.Now().Unix() - 900, Kind: "text", Body: "x", Source: "imported"}
	r.st.UpsertMessage(ctx, &m)
	q := ok()
	q.ChatName = "Sam Owner"
	if res := r.s.Send(ctx, q); res.Status != "refused" || !strings.Contains(res.Detail, "does not match") {
		t.Fatalf("got %+v", res)
	}
}
