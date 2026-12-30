package store

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// Two processes (the running bridge and the importer) write the same
// database at once. Before _txlock=immediate this failed with
// "database is locked" (seen on 2026-12-14 at row 17,017 of the import).
func TestTwoWritersDoNotLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.db")
	a, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	write := func(s *Store, prefix string) {
		defer wg.Done()
		for i := 0; i < 1500; i++ {
			m := &Message{Account: "personal", ChatJID: fmt.Sprintf("%d@lid", i%40), MsgID: fmt.Sprintf("%s%d", prefix, i),
				TS: int64(1000 + i), Kind: "text", Body: "x", Source: "live"}
			if _, err := s.UpsertMessage(ctx, m); err != nil {
				errs <- fmt.Errorf("%s row %d: %w", prefix, i, err)
				return
			}
		}
	}
	wg.Add(3)
	go write(a, "a")
	go write(b, "b")
	go func() { // the connector reading meanwhile
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if _, err := ro.Unanswered(ctx, UnansweredQuery{}); err != nil {
				errs <- fmt.Errorf("reader: %w", err)
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	var n int
	a.DB.QueryRow(`SELECT count(*) FROM messages`).Scan(&n)
	if n != 3000 {
		t.Fatalf("want 3000 rows, got %d", n)
	}
}
