package store

import (
	"context"
	"path/filepath"
	"testing"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func chatName(t *testing.T, s *Store, account, chat string) (string, string) {
	t.Helper()
	var n, src string
	s.DB.QueryRow(`SELECT coalesce(name,''), coalesce(name_source,'') FROM chats WHERE account = ? AND chat_jid = ?`, account, chat).Scan(&n, &src)
	return n, src
}

// An earlier import stored the owner's own name as the chat name of direct
// chats. That must never name someone else's chat.
func TestDirectChatNamedAfterOtherPerson(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if err := s.AddOwnNames(ctx, "Sam Owner"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []Message{
		{Account: "personal", ChatJID: "741@lid", MsgID: "o1", ChatName: "Sam Owner", SenderName: "Sam Owner", FromMe: true, TS: 100, Kind: "text", Body: "hi", Source: "imported"},
		{Account: "personal", ChatJID: "741@lid", MsgID: "i1", ChatName: "Sam Owner", SenderName: "Robin", TS: 200, Kind: "text", Body: "hello", Source: "imported"},
		{Account: "personal", ChatJID: "742@lid", MsgID: "o2", ChatName: "Sam Owner", FromMe: true, TS: 100, Kind: "text", Body: "x", Source: "imported"},
		{Account: "personal", ChatJID: "743@lid", MsgID: "i3", SenderName: "Sam Owner", TS: 100, Kind: "text", Body: "x", Source: "live"},
		{Account: "personal", ChatJID: "120@g.us", MsgID: "g1", ChatName: "Villa 23", SenderName: "Omar", IsGroup: true, TS: 100, Kind: "text", Body: "x", Source: "imported"},
	} {
		m := m
		if _, err := s.UpsertMessage(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	if n, src := chatName(t, s, "personal", "741@lid"); n != "Robin" || src != NamePushName {
		t.Errorf("741: %q %q", n, src)
	}
	if n, _ := chatName(t, s, "personal", "742@lid"); n != "" {
		t.Errorf("742 has only the owner's own message, name must stay empty: %q", n)
	}
	if n, _ := chatName(t, s, "personal", "743@lid"); n != "" {
		t.Errorf("an incoming push name equal to the owner's own name must not be used: %q", n)
	}
	if n, _ := chatName(t, s, "personal", "120@g.us"); n != "Villa 23" {
		t.Errorf("group: %q", n)
	}
	// The saved contact name wins, and a later push name does not undo it.
	if err := s.SetDirectName(ctx, "personal", "741@lid", "Camel Desert Camp", NameContact); err != nil {
		t.Fatal(err)
	}
	m := Message{Account: "personal", ChatJID: "741@lid", MsgID: "i4", SenderName: "Cam", TS: 300, Kind: "text", Body: "x", Source: "live"}
	s.UpsertMessage(ctx, &m)
	if n, src := chatName(t, s, "personal", "741@lid"); n != "Camel Desert Camp" || src != NameContact {
		t.Errorf("contact name lost: %q %q", n, src)
	}
	// Backfill: contact, then push name, then number.
	lookup := func(_ context.Context, chat string) (string, string, string) {
		switch chat {
		case "742@lid":
			return "", "", "+15550001"
		case "743@lid":
			return "Jo Bloggs", "", "+15550002"
		}
		return "", "", ""
	}
	if _, err := s.BackfillDirectNames(ctx, "personal", lookup); err != nil {
		t.Fatal(err)
	}
	for chat, want := range map[string][2]string{
		"741@lid": {"Cam", NamePushName}, // no contact any more: latest push name
		"742@lid": {"+15550001", NamePhone},
		"743@lid": {"Jo Bloggs", NameContact},
	} {
		if n, src := chatName(t, s, "personal", chat); n != want[0] || src != want[1] {
			t.Errorf("backfill %s: %q %q, want %v", chat, n, src, want)
		}
	}
	// Messages no longer carry the observer's chat name for direct chats.
	var cn any
	s.DB.QueryRow(`SELECT chat_name FROM messages WHERE msg_id = 'i1'`).Scan(&cn)
	msgs, _ := s.Messages(ctx, MessageQuery{Accounts: []string{"personal"}, ChatJID: "741@lid", IncludeGroups: true, Limit: 10})
	for _, m := range msgs {
		if m.ChatName == "Sam Owner" {
			t.Errorf("read tools still show the owner's name for this chat")
		}
	}
}

func TestSwapAccounts(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	s.LinkAccount(ctx, "personal", "111:1@s.whatsapp.net", "", "")
	s.LinkAccount(ctx, "work", "222:1@s.whatsapp.net", "", "")
	for _, m := range []Message{
		// live on the device labelled personal (really work)
		{Account: "personal", ChatJID: "500@lid", MsgID: "w1", SenderName: "Dorsaf", TS: 100, Kind: "text", Body: "cv", Source: "live"},
		// imported from the personal observer: stays personal
		{Account: "personal", ChatJID: "600@lid", MsgID: "p1", SenderName: "Abril", TS: 90, Kind: "text", Body: "hi", Source: "imported"},
		// live on the device labelled work (really personal)
		{Account: "work", ChatJID: "600@lid", MsgID: "p2", SenderName: "Abril", TS: 110, Kind: "text", Body: "again", Source: "live"},
		// a group both numbers are in: same id under both labels
		{Account: "personal", ChatJID: "9@g.us", MsgID: "g1", ChatName: "Villa", IsGroup: true, TS: 100, Kind: "text", Body: "x", Source: "live"},
		{Account: "work", ChatJID: "9@g.us", MsgID: "g1", ChatName: "Villa", IsGroup: true, TS: 100, Kind: "text", Body: "x", Source: "live"},
	} {
		m := m
		if _, err := s.UpsertMessage(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	st, err := s.SwapAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.ImportedRowsRemoved != 1 {
		t.Errorf("imported removed: %d", st.ImportedRowsRemoved)
	}
	count := func(account, id string) int {
		var n int
		s.DB.QueryRow(`SELECT count(*) FROM messages WHERE account = ? AND msg_id = ?`, account, id).Scan(&n)
		return n
	}
	if count("work", "w1") != 1 || count("personal", "w1") != 0 {
		t.Error("work number's live message must move to work")
	}
	if count("personal", "p2") != 1 || count("work", "p2") != 0 {
		t.Error("personal number's live message must move to personal")
	}
	if count("personal", "g1") != 1 || count("work", "g1") != 1 {
		t.Error("shared group message must stay under both")
	}
	accs, _ := s.Accounts(ctx)
	for _, a := range accs {
		if (a.Name == "personal") != (a.JID == "222:1@s.whatsapp.net") {
			t.Errorf("account %s now %s", a.Name, a.JID)
		}
	}
	var lastIn int64
	s.DB.QueryRow(`SELECT coalesce(last_in_ts,0) FROM chats WHERE account = 'personal' AND chat_jid = '600@lid'`).Scan(&lastIn)
	if lastIn != 110 {
		t.Errorf("chat clocks must be recomputed: %d", lastIn)
	}
}
