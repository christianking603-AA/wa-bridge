package sender

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	logstore "wabridge/internal/store"
)

// A made-up number: +44 7700 900123 (a UK drama number, never assigned).
const newDigits = "447700900123"

func newChatRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.tr.directory = map[string]Lookup{
		newDigits:      {Phone: "+" + newDigits, OnWhatsApp: true, ChatJID: "777@lid", PhoneJID: newDigits + "@s.whatsapp.net", BusinessName: "Rivera Plumbing"},
		"447700900999": {Phone: "+447700900999", OnWhatsApp: true, ChatJID: "900@lid", PhoneJID: "447700900999@s.whatsapp.net"},
	}
	if err := r.st.SetNewChats(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNormPhone(t *testing.T) {
	for in, want := range map[string]string{
		"+44 7700 900123":   newDigits,
		"0044-7700-900123":  newDigits,
		"+1 (555) 010.9999": "15550109999",
	} {
		if got, why := normPhone(in); got != want {
			t.Errorf("%q: got %q (%s), want %q", in, got, why, want)
		}
	}
	for _, in := range []string{"07700 900123", "7700900123", "+44 7700 abc", "+12", "+1234567890123456"} {
		if got, why := normPhone(in); got != "" || why == "" {
			t.Errorf("%q should be refused, got %q", in, got)
		}
	}
}

func TestNewChatsNeedTheirSwitch(t *testing.T) {
	r := newRig(t) // sending on, new chats off
	ctx := context.Background()
	if res := r.s.LookupNumber(ctx, Request{Account: "work", Phone: "+44 7700 900123"}); res.Status != "refused" || !strings.Contains(res.Detail, "new-chats on") {
		t.Fatalf("lookup with the switch off: %+v", res)
	}
	if r.tr.lookups != 0 {
		t.Fatal("nothing may reach WhatsApp with the switch off")
	}
	res := r.s.NewGroup(ctx, Request{Account: "work", GroupName: "Site", Members: []string{"900@lid"}})
	if res.Status != "refused" || len(r.tr.groups) != 0 {
		t.Fatalf("group with the switch off: %+v", res)
	}
	// And the sending switch still rules over both.
	r2 := newChatRig(t)
	_ = r2.st.SetSending(ctx, false)
	if res := r2.s.LookupNumber(ctx, Request{Account: "work", Phone: "+44 7700 900123"}); res.Status != "refused" || !strings.Contains(res.Detail, "sending is switched off") {
		t.Fatalf("lookup with sending off: %+v", res)
	}
}

func TestLookup(t *testing.T) {
	r := newChatRig(t)
	ctx := context.Background()
	res := r.s.LookupNumber(ctx, Request{Account: "work", Phone: "+44 7700 900123"})
	if res.Status != "ok" || res.Lookup == nil || !res.Lookup.OnWhatsApp || res.Lookup.ChatJID != "777@lid" || res.Lookup.ExistingChat != "" {
		t.Fatalf("new number: %+v %+v", res, res.Lookup)
	}
	res = r.s.LookupNumber(ctx, Request{Account: "work", Phone: "+44 7700 900999"})
	if res.Lookup == nil || res.Lookup.ExistingChat != "900@lid" || res.Lookup.ExistingName != "Alex Rivera" {
		t.Fatalf("a number already in the log must say so: %+v", res.Lookup)
	}
	res = r.s.LookupNumber(ctx, Request{Account: "work", Phone: "+44 7700 900555"})
	if res.Lookup == nil || res.Lookup.OnWhatsApp {
		t.Fatalf("a number without WhatsApp: %+v", res.Lookup)
	}
	if res := r.s.LookupNumber(ctx, Request{Account: "work", Phone: "07700 900123"}); res.Status != "refused" {
		t.Fatalf("a number without its country code: %+v", res)
	}
	// Lookups are logged without counting as sends.
	if n, _ := r.st.CountSends(ctx, "work", 0); n != 0 {
		t.Fatalf("lookups must not count as sends: %d", n)
	}
	// Daily limit.
	r.s.Policy.LookupsPerDay = 4
	if res := r.s.LookupNumber(ctx, Request{Account: "work", Phone: "+44 7700 900123"}); res.Status != "ok" {
		t.Fatalf("4th lookup: %+v", res)
	}
	if res := r.s.LookupNumber(ctx, Request{Account: "work", Phone: "+44 7700 900123"}); res.Status != "refused" || !strings.Contains(res.Detail, "daily limit") {
		t.Fatalf("5th lookup over a limit of 4: %+v", res)
	}
}

func newChatReq() Request {
	return Request{Op: logstore.OpNewChat, Account: "work", Phone: "+44 7700 900123", ChatJID: "777@lid", ChatName: "Rivera Plumbing", Text: "Hello, this is about the quote"}
}

func TestStartChat(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		edit func(*Request)
		want string
	}{
		{"wrong id", func(q *Request) { q.ChatJID = "778@lid" }, "look the number up again"},
		{"no whatsapp", func(q *Request) { q.Phone = "+44 7700 900555" }, "not on WhatsApp"},
		{"already a chat", func(q *Request) { q.Phone = "+44 7700 900999"; q.ChatJID = "900@lid" }, "already in the work chats"},
		{"file", func(q *Request) { q.File = "x.pdf"; q.FileFingerprint = "abc" }, "text only"},
		{"reply", func(q *Request) { q.ReplyTo = "in1" }, "nothing to reply to"},
		{"empty", func(q *Request) { q.Text = " " }, "empty"},
		{"em dash", func(q *Request) { q.Text = "Hi \u2014 there" }, "em dash"},
		{"bad phone", func(q *Request) { q.Phone = "12345" }, "phone"},
	}
	for _, c := range cases {
		r := newChatRig(t)
		q := newChatReq()
		c.edit(&q)
		if res := r.s.Send(ctx, q); res.Status != "refused" || !strings.Contains(res.Detail, c.want) {
			t.Errorf("%s: %+v", c.name, res)
		}
		if len(r.tr.sent) != 0 {
			t.Errorf("%s: something was sent", c.name)
		}
	}

	r := newChatRig(t)
	res := r.s.Send(ctx, newChatReq())
	if res.Status != "sent" || len(r.tr.sent) != 1 || r.tr.sent[0].ChatJID != "777@lid" {
		t.Fatalf("first message: %+v", res)
	}
	cs, err := r.st.Chat(ctx, "work", "777@lid", false)
	if err != nil || cs == nil || cs.Name != "Rivera Plumbing" {
		t.Fatalf("the new chat must be in the log with a name: %+v %v", cs, err)
	}
	// Now it is an ordinary chat: a second "new chat" is refused, an
	// ordinary message works.
	q := newChatReq()
	q.Text = "And one more thing"
	if res := r.s.Send(ctx, q); res.Status != "refused" || !strings.Contains(res.Detail, "already in the work chats") {
		t.Fatalf("second new chat to the same number: %+v", res)
	}
	if res := r.s.Send(ctx, Request{Account: "work", ChatJID: "777@lid", ChatName: "Rivera Plumbing", Text: "And one more thing"}); res.Status != "sent" {
		t.Fatalf("ordinary message to the new chat: %+v", res)
	}
	// An ordinary message cannot reach a number the log has never seen.
	if res := r.s.Send(ctx, Request{Account: "work", ChatJID: "779@lid", ChatName: "Someone", Text: "hi"}); res.Status != "refused" || !strings.Contains(res.Detail, "start a new chat") {
		t.Fatalf("ordinary message to an unknown chat: %+v", res)
	}
}

func TestNewChatDailyLimit(t *testing.T) {
	r := newChatRig(t)
	ctx := context.Background()
	r.s.Policy.NewChatsPerDay = 1
	if res := r.s.Send(ctx, newChatReq()); res.Status != "sent" {
		t.Fatalf("first: %+v", res)
	}
	r.tr.directory["447700900124"] = Lookup{Phone: "+447700900124", OnWhatsApp: true, ChatJID: "780@lid"}
	q := newChatReq()
	q.Phone, q.ChatJID = "+44 7700 900124", "780@lid"
	if res := r.s.Send(ctx, q); res.Status != "refused" || !strings.Contains(res.Detail, "new chats") {
		t.Fatalf("over the daily limit: %+v", res)
	}
	// A day later it works again.
	r.now = r.now.Add(25 * time.Hour)
	if res := r.s.Send(ctx, q); res.Status != "sent" {
		t.Fatalf("next day: %+v", res)
	}
}

func groupReq() Request {
	return Request{Op: logstore.OpNewGroup, Account: "work", GroupName: "Kitchen job", Members: []string{"900@lid"}, Text: "Welcome, all updates here"}
}

func TestNewGroup(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		edit func(*Request)
		want string
	}{
		{"no name", func(q *Request) { q.GroupName = " " }, "needs a name"},
		{"long name", func(q *Request) { q.GroupName = "A group name that is far too long" }, "WhatsApp allows 25"},
		{"two lines", func(q *Request) { q.GroupName = "Kitchen\njob" }, "one line"},
		{"em dash", func(q *Request) { q.GroupName = "Kitchen \u2014 job" }, "em dash"},
		{"no members", func(q *Request) { q.Members = nil }, "at least one member"},
		{"unknown member", func(q *Request) { q.Members = []string{"900@lid", "555@lid"} }, "not a chat in the work log"},
		{"group as member", func(q *Request) { q.Members = []string{"120363@g.us"} }, "direct chats"},
		{"twice", func(q *Request) { q.Members = []string{"900@lid", "900@lid"} }, "twice"},
		{"other account", func(q *Request) { q.Members = []string{"901@lid"} }, "not a chat in the work log"},
	}
	for _, c := range cases {
		r := newChatRig(t)
		q := groupReq()
		c.edit(&q)
		if res := r.s.NewGroup(ctx, q); res.Status != "refused" || !strings.Contains(res.Detail, c.want) {
			t.Errorf("%s: %+v", c.name, res)
		}
		if len(r.tr.groups) != 0 || len(r.tr.sent) != 0 {
			t.Errorf("%s: something reached WhatsApp", c.name)
		}
	}

	r := newChatRig(t)
	res := r.s.NewGroup(ctx, groupReq())
	if res.Status != "created" || res.ChatJID == "" || res.MsgID == "" || res.Members != 1 || res.Detail != "" {
		t.Fatalf("create: %+v", res)
	}
	if len(r.tr.groups) != 1 || r.tr.groups[0].Name != "Kitchen job" || len(r.tr.sent) != 1 || r.tr.sent[0].ChatJID != res.ChatJID {
		t.Fatalf("transport: %+v %+v", r.tr.groups, r.tr.sent)
	}
	cs, err := r.st.Chat(ctx, "work", res.ChatJID, false)
	if err != nil || cs == nil || cs.Name != "Kitchen job" {
		t.Fatalf("the group must be in the log with its name: %+v %v", cs, err)
	}
	// The same group again straight away is a double request.
	if res := r.s.NewGroup(ctx, groupReq()); res.Status != "refused" || !strings.Contains(res.Detail, "not creating it twice") {
		t.Fatalf("double: %+v", res)
	}
	// Daily limit (2 by default): one more is fine, a third is not.
	q := groupReq()
	q.GroupName = "Bathroom job"
	if res := r.s.NewGroup(ctx, q); res.Status != "created" {
		t.Fatalf("second group: %+v", res)
	}
	q.GroupName = "Garden job"
	if res := r.s.NewGroup(ctx, q); res.Status != "refused" || !strings.Contains(res.Detail, "new groups") {
		t.Fatalf("third group: %+v", res)
	}
	// Without a first message, nothing is sent after creating.
	r2 := newChatRig(t)
	q = groupReq()
	q.Text = ""
	if res := r2.s.NewGroup(ctx, q); res.Status != "created" || len(r2.tr.sent) != 0 {
		t.Fatalf("group without a message: %+v", res)
	}
}

func TestNewGroupFailure(t *testing.T) {
	r := newChatRig(t)
	r.tr.fail = errors.New("timed out")
	res := r.s.NewGroup(context.Background(), groupReq())
	if res.Status != "failed" || !strings.Contains(res.Detail, "check WhatsApp on the phone") {
		t.Fatalf("%+v", res)
	}
	// A failure counts against the daily limit (it may have been created).
	if n, _ := r.st.CountOps(context.Background(), "work", logstore.OpNewGroup, 0); n != 1 {
		t.Fatalf("failed creation must count: %d", n)
	}
}
