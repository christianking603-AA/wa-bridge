package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestBackfillQueue(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, m := range []Message{
		{Account: "work", ChatJID: "1@lid", MsgID: "a1", TS: 100, Kind: "text", Body: "x", Source: "history"},
		{Account: "work", ChatJID: "1@lid", MsgID: "a2", TS: 900, Kind: "text", Body: "x", Source: "live", FromMe: true},
		{Account: "work", ChatJID: "2@lid", MsgID: "b1", TS: 500, Kind: "text", Body: "x", Source: "live"},
		{Account: "work", ChatJID: "2@lid", MsgID: "export-1", TS: 50, Kind: "text", Body: "x", Source: "export"},
		{Account: "work", ChatJID: "status@broadcast", MsgID: "s1", TS: 950, Kind: "text", Body: "x", Source: "live"},
		{Account: "personal", ChatJID: "3@lid", MsgID: "c1", TS: 999, Kind: "text", Body: "x", Source: "live"},
	} {
		m := m
		if _, err := s.UpsertMessage(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	// Most recently active chat first, anchored on its oldest real message.
	tg, ok, err := s.NextBackfill(ctx, "work", 1000, 180)
	if err != nil || !ok || tg.ChatJID != "1@lid" || tg.OldestID != "a1" || tg.OldestTS != 100 || tg.OldestMine {
		t.Fatalf("first: %+v %v %v", tg, ok, err)
	}
	if _, err := s.RecordBackfillAsk(ctx, "work", "1@lid", 100, 1000, false, 2); err != nil {
		t.Fatal(err)
	}
	// Asked just now: the next chat comes up, anchored on a real message,
	// not the exported one.
	tg, ok, _ = s.NextBackfill(ctx, "work", 1001, 180)
	if !ok || tg.ChatJID != "2@lid" || tg.OldestID != "b1" {
		t.Fatalf("second: %+v", tg)
	}
	_, _ = s.RecordBackfillAsk(ctx, "work", "2@lid", 500, 1001, false, 2)
	if _, ok, _ := s.NextBackfill(ctx, "work", 1002, 180); ok {
		t.Fatal("nothing is due until the retry time passes; status chats are never asked")
	}
	// Two answered rounds with nothing older finish a chat.
	if done, _ := s.RecordBackfillAsk(ctx, "work", "1@lid", 100, 1200, true, 2); done {
		t.Fatal("one empty round is not enough")
	}
	if done, _ := s.RecordBackfillAsk(ctx, "work", "1@lid", 100, 1400, true, 2); !done {
		t.Fatal("two empty rounds finish the chat")
	}
	// Progress resets the count.
	_, _ = s.RecordBackfillAsk(ctx, "work", "2@lid", 400, 1300, true, 3)
	_, _ = s.RecordBackfillAsk(ctx, "work", "2@lid", 300, 1500, false, 3)
	var np int
	s.DB.QueryRow(`SELECT no_progress FROM backfill WHERE chat_jid = '2@lid'`).Scan(&np)
	if np != 0 {
		t.Fatalf("progress must reset the count: %d", np)
	}
	p, err := s.BackfillStatus(ctx, "work")
	if err != nil || p.Chats != 2 || p.Done != 1 || p.Started != 1 || p.OldestTS != 100 {
		t.Fatalf("status: %+v %v", p, err)
	}
	if err := s.ResetBackfill(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.BackfillStatus(ctx, "work"); p.Done != 0 || p.Rounds != 0 {
		t.Fatalf("after restart: %+v", p)
	}
	if on, _ := s.BackfillEnabled(ctx); on {
		t.Fatal("backfill starts off")
	}
}
