package bridge

// Older history (backfill). WhatsApp's first sync after linking holds what
// the phone chooses to send, usually about a year. While the owner has
// switched backfill on (wa-bridge backfill on), this asks the owner's own
// phone, one chat at a time, for the 50 messages before the oldest one the
// log has, the same request WhatsApp Desktop makes when you scroll up. The
// answers arrive as ON_DEMAND history syncs and are logged like any other
// history.
//
// The request goes only to the owner's own phone (a peer message), never to
// a contact; it does not touch read state, presence or notifications. This
// file holds the bridge's one SendPeerMessage call, and internal/safety
// allows it here and nowhere else, only around BuildHistorySyncRequest.

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const (
	backfillEvery         = 12 * time.Second // one request at most this often per number
	backfillRetry         = 3 * 60           // seconds before the same chat is asked again
	backfillCount         = 50               // messages per request (WhatsApp's recommended size)
	backfillMaxNoProgress = 2                // answered rounds with nothing older before a chat is done
	backfillUnanswered    = 5                // requests without any answer before backing off
	backfillBackoff       = 10 * time.Minute // wait between tries while the phone is not answering
	backfillAfterSync     = 10 * time.Minute // wait after the last first-sync chunk
)

// noteHistory is called for every history chunk.
func (a *Account) noteHistory(onDemand bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if onDemand {
		a.lastAnswer = time.Now()
		a.unanswered = 0
	} else {
		a.lastFullSync = time.Now()
	}
}

// RunBackfill runs until ctx ends. It does nothing while the switch is off.
func (a *Account) RunBackfill(ctx context.Context) {
	tick := time.NewTicker(backfillEvery)
	defer tick.Stop()
	var pausedUntil time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if time.Now().Before(pausedUntil) {
			continue
		}
		on, err := a.st.BackfillEnabled(ctx)
		if err != nil || !on || !a.Client.IsConnected() || !a.Client.IsLoggedIn() {
			continue
		}
		a.mu.Lock()
		syncing := time.Since(a.lastFullSync) < backfillAfterSync
		silent := a.unanswered >= backfillUnanswered
		a.mu.Unlock()
		if syncing {
			continue
		}
		if silent {
			// The phone has not answered the last few requests: it is
			// probably offline. Try once more, then wait.
			pausedUntil = time.Now().Add(backfillBackoff)
			a.log.Printf("[%s] backfill: the phone is not answering; trying again every %s", a.Name, backfillBackoff)
		}
		a.backfillOnce(ctx)
	}
}

func (a *Account) backfillOnce(ctx context.Context) {
	now := time.Now()
	t, ok, err := a.st.NextBackfill(ctx, a.Name, now.Unix(), backfillRetry)
	if err != nil {
		a.must(err, "backfill-next")
		return
	}
	if !ok {
		return
	}
	a.mu.Lock()
	answered := !a.lastAnswer.IsZero() && a.lastAnswer.Unix() > t.AskedAt
	a.mu.Unlock()
	// Nothing older arrived for this chat, although the phone has answered
	// since the last request: it has nothing older for it.
	noProgress := t.AskedAt > 0 && t.OldestTS >= t.AskedTS && answered
	done, err := a.st.RecordBackfillAsk(ctx, a.Name, t.ChatJID, t.OldestTS, now.Unix(), noProgress, backfillMaxNoProgress)
	if err != nil {
		a.must(err, "backfill-record")
		return
	}
	if done {
		a.st.Event(ctx, a.Name, "backfill-chat-done", "")
		return
	}
	chat, err := types.ParseJID(t.ChatJID)
	if err != nil {
		_ = a.st.FinishBackfill(ctx, a.Name, t.ChatJID)
		return
	}
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: t.OldestMine, IsGroup: chat.Server == types.GroupServer},
		ID:            types.MessageID(t.OldestID),
		Timestamp:     time.Unix(t.OldestTS, 0),
	}
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := a.Client.SendPeerMessage(sctx, a.Client.BuildHistorySyncRequest(info, backfillCount)); err != nil {
		a.log.Printf("[%s] backfill request failed: %v", a.Name, err)
		return
	}
	a.mu.Lock()
	a.unanswered++
	a.mu.Unlock()
}
