package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

const (
	acc  = "personal"
	chat = "111111111111111@lid" // synthetic
	grp  = "120363000000000000@g.us"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return time.Unix(2_000_000_000, 0) })
	t.Cleanup(func() { s.Close() })
	return s
}

func put(t *testing.T, s *Store, m Message) UpsertResult {
	t.Helper()
	if m.Account == "" {
		m.Account = acc
	}
	if m.ChatJID == "" {
		m.ChatJID = chat
	}
	if m.Kind == "" {
		m.Kind = "text"
	}
	if m.Source == "" {
		m.Source = "live"
	}
	r, err := s.UpsertMessage(context.Background(), &m)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func state(t *testing.T, s *Store, c string) ChatState {
	t.Helper()
	cs, err := s.Chat(context.Background(), acc, c, true)
	if err != nil || cs == nil {
		t.Fatalf("chat state: %v %v", cs, err)
	}
	return *cs
}

func TestIncomingThenReadOnPhoneThenReply(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	put(t, s, Message{MsgID: "in1", TS: 1000, Body: "Can we move to Thursday?"})
	put(t, s, Message{MsgID: "in2", TS: 1010, Body: "Same time?"})

	st := state(t, s, chat)
	if st.LastInTS != 1010 || st.Read || st.ReadKnown || st.Waiting != 2 {
		t.Fatalf("after incoming: %+v", st)
	}

	// The owner reads the first message on their phone: the second is still unread.
	if err := s.MarkReadByIDs(ctx, acc, chat, []string{"in1"}, 1100, "read"); err != nil {
		t.Fatal(err)
	}
	st = state(t, s, chat)
	if st.Read || st.ReadUpToTS != 1000 || !st.ReadKnown {
		t.Fatalf("after partial read: %+v", st)
	}
	// Then the second, with read receipts off on their phone (read-self).
	if err := s.MarkReadByIDs(ctx, acc, chat, []string{"in2"}, 1200, "read-self"); err != nil {
		t.Fatal(err)
	}
	st = state(t, s, chat)
	if !st.Read || st.ReadSource != "read-self" {
		t.Fatalf("after full read: %+v", st)
	}

	list, err := s.Unanswered(ctx, UnansweredQuery{Since: 0})
	if err != nil || len(list) != 1 {
		t.Fatalf("read but unanswered must still be listed: %v %v", list, err)
	}
	if only, _ := s.Unanswered(ctx, UnansweredQuery{Since: 0, OnlyUnread: true}); len(only) != 0 {
		t.Fatalf("unread-only must skip a chat they have read: %v", only)
	}

	// The owner replies from their phone.
	put(t, s, Message{MsgID: "out1", TS: 1300, FromMe: true, Body: "Thursday works"})
	st = state(t, s, chat)
	if st.LastOutTS != 1300 || st.Waiting != 0 {
		t.Fatalf("after reply: %+v", st)
	}
	if list, _ := s.Unanswered(ctx, UnansweredQuery{Since: 0}); len(list) != 0 {
		t.Fatalf("answered chat listed: %v", list)
	}

	// A new incoming message reopens it.
	put(t, s, Message{MsgID: "in3", TS: 1400, Body: "Great, see you"})
	list, _ = s.Unanswered(ctx, UnansweredQuery{Since: 1350})
	if len(list) != 1 || list[0].Waiting != 1 || list[0].Read {
		t.Fatalf("new incoming: %+v", list)
	}
	// --since excludes chats whose last incoming message is older.
	if list, _ := s.Unanswered(ctx, UnansweredQuery{Since: 1500}); len(list) != 0 {
		t.Fatalf("since filter: %v", list)
	}
}

func TestReplyImpliesRead(t *testing.T) {
	s := open(t)
	put(t, s, Message{MsgID: "in1", TS: 1000})
	put(t, s, Message{MsgID: "out1", TS: 1100, FromMe: true})
	st := state(t, s, chat)
	if !st.Read || st.ReadSource != "own-reply" {
		t.Fatalf("%+v", st)
	}
}

func TestReactionsDoNotCountAsReplyOrIncoming(t *testing.T) {
	s := open(t)
	put(t, s, Message{MsgID: "in1", TS: 1000})
	put(t, s, Message{MsgID: "r1", TS: 1100, FromMe: true, Kind: "reaction", Body: "ok", ReplyToID: "in1"})
	st := state(t, s, chat)
	if st.LastOutTS != 0 {
		t.Fatalf("a reaction is not a reply: %+v", st)
	}
	if !st.Read {
		t.Fatalf("but it shows they saw the chat: %+v", st)
	}
	put(t, s, Message{MsgID: "r2", TS: 1200, Kind: "reaction", Body: "x"})
	if st := state(t, s, chat); st.LastInTS != 1000 {
		t.Fatalf("an incoming reaction must not move last_in: %+v", st)
	}
}

func TestMarkChatReadAndUnread(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	put(t, s, Message{MsgID: "in1", TS: 1000})
	if err := s.ApplyMarkChatAsRead(ctx, acc, chat, true, 1000, 1050); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s, chat); !st.Read || st.ReadSource != "app-state" {
		t.Fatalf("%+v", st)
	}
	if err := s.ApplyMarkChatAsRead(ctx, acc, chat, false, 0, 1060); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s, chat); st.Read || !st.MarkedUnread {
		t.Fatalf("marked unread: %+v", st)
	}
}

func TestReceiptForUnknownMessageUsesReceiptTime(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	put(t, s, Message{MsgID: "in1", TS: 1000})
	if err := s.MarkReadByIDs(ctx, acc, chat, []string{"not-logged-yet"}, 1500, "read"); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s, chat); !st.Read {
		t.Fatalf("%+v", st)
	}
	put(t, s, Message{MsgID: "in2", TS: 1600})
	if st := state(t, s, chat); st.Read {
		t.Fatalf("a later message must be unread: %+v", st)
	}
}

func TestReadNeverMovesBackwards(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	put(t, s, Message{MsgID: "in1", TS: 1000})
	put(t, s, Message{MsgID: "in2", TS: 2000})
	s.MarkReadByIDs(ctx, acc, chat, []string{"in2"}, 2100, "read")
	s.MarkReadByIDs(ctx, acc, chat, []string{"in1"}, 2200, "read") // late receipt for the older one
	if st := state(t, s, chat); st.ReadUpToTS != 2000 {
		t.Fatalf("%+v", st)
	}
}

func TestHistoryUnreadCount(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for i, ts := range []int64{100, 200, 300, 400} {
		put(t, s, Message{MsgID: "h" + string(rune('a'+i)), TS: ts, Source: "history"})
	}
	if err := s.ApplyHistoryChat(ctx, HistoryChat{Account: acc, ChatJID: chat, Name: "Malik", UnreadCount: 2}); err != nil {
		t.Fatal(err)
	}
	st := state(t, s, chat)
	if st.ReadUpToTS != 200 || st.Read || st.Name != "Malik" || st.ReadSource != "history" {
		t.Fatalf("two newest unread: %+v", st)
	}
	// Live information wins over a later history chunk.
	s.MarkReadByIDs(ctx, acc, chat, []string{"hd"}, 500, "read")
	s.ApplyHistoryChat(ctx, HistoryChat{Account: acc, ChatJID: chat, UnreadCount: 3})
	if st := state(t, s, chat); !st.Read {
		t.Fatalf("history must not undo a live read: %+v", st)
	}
}

func TestGroupsMutedAndIgnoredAreFilteredByDefault(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	put(t, s, Message{ChatJID: grp, MsgID: "g1", TS: 1000, IsGroup: true})
	put(t, s, Message{ChatJID: "222@lid", MsgID: "m1", TS: 1000})
	put(t, s, Message{ChatJID: "333@lid", MsgID: "i1", TS: 1000})
	put(t, s, Message{ChatJID: "status@broadcast", MsgID: "s1", TS: 1000})
	s.SetMute(ctx, acc, "222@lid", -1)
	s.SetPriority(ctx, acc, "333@lid", "ignore")
	if l, _ := s.Unanswered(ctx, UnansweredQuery{}); len(l) != 0 {
		t.Fatalf("default filters: %+v", l)
	}
	l, _ := s.Unanswered(ctx, UnansweredQuery{IncludeGroups: true, IncludeMuted: true, IncludeIgnore: true})
	if len(l) != 3 {
		t.Fatalf("all but status: %+v", l)
	}
}

func TestImportMergesWithLiveCopy(t *testing.T) {
	s := open(t)
	if r := put(t, s, Message{MsgID: "x", TS: 1000, Body: "live text", ReplyToID: "q"}); r != Inserted {
		t.Fatal(r)
	}
	r := put(t, s, Message{MsgID: "x", TS: 1000, Body: "observer text", Source: "imported", ImportLabel: "obs",
		MediaPath: "/m/a.jpg", MediaStatus: "saved", MediaSize: 5})
	if r != Merged {
		t.Fatalf("want merged, got %v", r)
	}
	var body, src, path string
	var imported int
	s.DB.QueryRow(`SELECT body, source, imported, media_path FROM messages WHERE msg_id = 'x'`).Scan(&body, &src, &imported, &path)
	if body != "live text" || src != "live" || imported != 1 || path != "/m/a.jpg" {
		t.Fatalf("merge: %q %q %d %q", body, src, imported, path)
	}
	if r := put(t, s, Message{MsgID: "x", TS: 1000, Source: "imported", ImportLabel: "obs"}); r != Unchanged {
		t.Fatalf("second import must be a no-op, got %v", r)
	}
	// A live copy arriving after an import upgrades the row and keeps the flag.
	put(t, s, Message{MsgID: "y", TS: 2000, Body: "[image]", Source: "imported", Kind: "image"})
	if r := put(t, s, Message{MsgID: "y", TS: 2000, Body: "caption", Kind: "image", Source: "history"}); r != Merged {
		t.Fatalf("got %v", r)
	}
	s.DB.QueryRow(`SELECT body, source, imported FROM messages WHERE msg_id = 'y'`).Scan(&body, &src, &imported)
	if body != "caption" || src != "history" || imported != 1 {
		t.Fatalf("upgrade: %q %q %d", body, src, imported)
	}
}

func TestEditKeepsOldTextAndRevokeKeepsMessage(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	put(t, s, Message{MsgID: "e", TS: 1000, Body: "old"})
	if err := s.ApplyEdit(ctx, acc, chat, "e", 1100, "new"); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyRevoke(ctx, acc, chat, "e", 1200); err != nil {
		t.Fatal(err)
	}
	var body, old string
	var revoked int64
	s.DB.QueryRow(`SELECT body, revoked_at FROM messages WHERE msg_id = 'e'`).Scan(&body, &revoked)
	s.DB.QueryRow(`SELECT old_body FROM message_edits WHERE msg_id = 'e'`).Scan(&old)
	if body != "new" || old != "old" || revoked != 1200 {
		t.Fatalf("%q %q %d", body, old, revoked)
	}
}

func TestUndecryptablePlaceholderIsReplaced(t *testing.T) {
	s := open(t)
	put(t, s, Message{MsgID: "u", TS: 1000, Kind: "undecryptable"})
	if st := state(t, s, chat); st.LastInTS != 0 {
		t.Fatalf("placeholder must not count: %+v", st)
	}
	if r := put(t, s, Message{MsgID: "u", TS: 1000, Body: "hello"}); r != Merged {
		t.Fatal(r)
	}
	if st := state(t, s, chat); st.LastInTS != 1000 || st.Preview != "hello" {
		t.Fatalf("%+v", st)
	}
}
