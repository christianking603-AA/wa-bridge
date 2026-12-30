package sender

// New chats and groups. Three requests, each behind the sending switch AND
// the separate new chats switch (both off until the owner turns them on):
//
//   - lookup: does this phone number have WhatsApp? A directory query; the
//     number's owner sees nothing. It returns the chat id Claude must quote
//     when it starts the chat, so the send goes to the number the owner saw.
//   - new_chat: a first text message to a number the log has never seen.
//     The bridge looks the number up again and refuses if the id changed.
//     Every ordinary check (rate limits, double sends, em dashes) applies.
//   - new_group: creates a group from direct chats already in the log, with
//     an optional first message.
//
// Daily limits per number: LookupsPerDay, NewChatsPerDay, NewGroupsPerDay.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	logstore "wabridge/internal/store"
)

// Lookup is what WhatsApp's directory says about a number.
type Lookup struct {
	Phone        string `json:"phone"`
	OnWhatsApp   bool   `json:"on_whatsapp"`
	ChatJID      string `json:"chat_jid,omitempty"`  // quote this when starting the chat
	PhoneJID     string `json:"phone_jid,omitempty"` // the same person by phone number
	BusinessName string `json:"business_name,omitempty"`
	SavedName    string `json:"saved_name,omitempty"` // as saved in the owner's contacts
	PushName     string `json:"push_name,omitempty"`  // the name they gave themselves, if the session has seen it

	// Set when the number is already in the log: use an ordinary message.
	ExistingChat string `json:"existing_chat,omitempty"`
	ExistingName string `json:"existing_name,omitempty"`
}

// MaxGroupNameChars is WhatsApp's own limit; a longer name is rejected.
const MaxGroupNameChars = 25

// normPhone turns "+44 7700 900123" or "0044-7700-900123" into digits with
// the country code. It refuses anything that is not a plausible full number.
func normPhone(p string) (string, string) {
	p = strings.TrimSpace(p)
	var b strings.Builder
	for _, r := range p {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' || r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return "", "phone must be a number with its country code, for example +44 7700 900123"
		}
	}
	d := strings.TrimPrefix(b.String(), "00")
	if !strings.HasPrefix(p, "+") && !strings.HasPrefix(p, "00") {
		return "", "phone must start with + and the country code, for example +44 7700 900123"
	}
	if len(d) < 8 || len(d) > 15 || d[0] == '0' {
		return "", "phone must be a full international number (8 to 15 digits with the country code)"
	}
	return d, ""
}

// knownAccount reports whether an account is one this bridge runs.
func (s *Sender) knownAccount(a string) bool {
	for _, x := range s.Accounts {
		if x == a {
			return true
		}
	}
	return false
}

// newChatsGate checks the two switches and the connection.
func (s *Sender) newChatsGate(ctx context.Context, account string) string {
	if !s.knownAccount(account) {
		return "account must be personal or work"
	}
	on, err := s.Store.SendingEnabled(ctx)
	if err != nil {
		return "could not read the sending switch: " + err.Error()
	}
	if !on {
		return "sending is switched off on the bridge (the owner turns it on with: sudo -u wabridge wa-bridge sending on)"
	}
	nc, err := s.Store.NewChatsEnabled(ctx)
	if err != nil {
		return "could not read the new chats switch: " + err.Error()
	}
	if !nc || !s.Policy.AllowNewChats {
		return "new chats and groups are switched off on the bridge (the owner turns them on with: sudo -u wabridge wa-bridge sending new-chats on)"
	}
	if !s.Transport.Connected(account) {
		return "the " + account + " number is not connected right now; nothing was done"
	}
	return ""
}

// underLimit checks one daily limit.
func (s *Sender) underLimit(ctx context.Context, account, op string, limit int, what string) string {
	if limit <= 0 {
		return ""
	}
	n, err := s.Store.CountOps(ctx, account, op, s.now().Add(-24*time.Hour).Unix())
	if err != nil {
		return "could not check the daily limit: " + err.Error()
	}
	if n >= limit {
		return fmt.Sprintf("daily limit: %d %s from %s in the last 24 hours (limit %d)", n, what, account, limit)
	}
	return ""
}

// existing finds a number already in the log, by either of its ids.
func (s *Sender) existing(ctx context.Context, account string, jids ...string) (string, string, error) {
	for _, j := range jids {
		if j == "" {
			continue
		}
		t, err := s.Store.SendTarget(ctx, account, j)
		if err != nil {
			return "", "", err
		}
		if t != nil {
			name := ""
			if len(t.Names) > 0 {
				name = t.Names[0]
			}
			return j, name, nil
		}
	}
	return "", "", nil
}

// LookupNumber checks whether a number has WhatsApp. Nothing is sent to it.
func (s *Sender) LookupNumber(ctx context.Context, req Request) Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := logstore.OutboxEntry{Account: req.Account, Op: logstore.OpLookup, TextSHA256: "-", RequestedAt: s.now().Unix()}
	refuse := func(why string) Result {
		entry.Status, entry.Detail = "refused", why
		id, err := s.Store.AddOutbox(ctx, entry)
		if err != nil {
			s.logf("outbox write failed: %v", err)
		}
		s.logf("lookup %d refused: account=%s reason=%s", id, req.Account, why)
		return Result{Status: "refused", Detail: why, OutboxID: id}
	}
	digits, why := normPhone(req.Phone)
	if why != "" {
		return refuse(why)
	}
	if why := s.newChatsGate(ctx, req.Account); why != "" {
		return refuse(why)
	}
	if why := s.underLimit(ctx, req.Account, logstore.OpLookup, s.Policy.LookupsPerDay, "number lookups"); why != "" {
		return refuse(why)
	}
	start := time.Now()
	l, err := s.Transport.Lookup(ctx, req.Account, digits)
	if err != nil {
		return Result{Status: "failed", Detail: "WhatsApp did not answer the lookup: " + err.Error()}
	}
	if l.OnWhatsApp {
		ex, name, err := s.existing(ctx, req.Account, l.ChatJID, l.PhoneJID)
		if err != nil {
			return Result{Status: "failed", Detail: "could not check the log: " + err.Error()}
		}
		l.ExistingChat, l.ExistingName = ex, name
	}
	entry.Status, entry.ChatJID = "looked_up", l.ChatJID
	id, err := s.Store.AddOutbox(ctx, entry)
	if err != nil {
		s.logf("outbox write failed: %v", err)
	}
	s.logf("lookup %d: account=%s on_whatsapp=%v known=%v in %s", id, req.Account, l.OnWhatsApp, l.ExistingChat != "", time.Since(start).Round(time.Millisecond))
	return Result{Status: "ok", OutboxID: id, Lookup: &l}
}

// checkNewChat runs the checks only a first message to a new number needs,
// and returns the name to give the new chat. The ordinary checks follow in
// check.
func (s *Sender) checkNewChat(ctx context.Context, req Request) (string, string) {
	digits, why := normPhone(req.Phone)
	if why != "" {
		return "", why
	}
	if why := s.newChatsGate(ctx, req.Account); why != "" {
		return "", why
	}
	if req.IsFile() {
		return "", "the first message to a new number is text only; send files once the chat exists"
	}
	if req.ReplyTo != "" {
		return "", "there is nothing to reply to in a new chat"
	}
	if strings.TrimSpace(req.Text) == "" {
		return "", "the first message is empty"
	}
	if why := s.underLimit(ctx, req.Account, logstore.OpNewChat, s.Policy.NewChatsPerDay, "new chats"); why != "" {
		return "", why
	}
	l, err := s.Transport.Lookup(ctx, req.Account, digits)
	if err != nil {
		return "", "WhatsApp did not answer the lookup, so nothing was sent: " + err.Error()
	}
	if !l.OnWhatsApp {
		return "", "this number is not on WhatsApp"
	}
	if req.ChatJID != l.ChatJID {
		return "", "chat_jid does not match what WhatsApp says for this number now; look the number up again and show the owner the result"
	}
	if ex, name, err := s.existing(ctx, req.Account, l.ChatJID, l.PhoneJID); err != nil {
		return "", "could not check the log: " + err.Error()
	} else if ex != "" {
		return "", fmt.Sprintf("this number is already in the %s chats (%s, %s); send an ordinary message instead", req.Account, name, ex)
	}
	name := firstNonEmpty(l.SavedName, l.BusinessName, l.PushName, "+"+digits)
	return name, ""
}

// NewGroup creates a group from direct chats in the log, with an
// optional first message.
func (s *Sender) NewGroup(ctx context.Context, req Request) Result {
	s.mu.Lock()
	defer s.mu.Unlock()

	members := append([]string(nil), req.Members...)
	sort.Strings(members)
	sum := sha256.Sum256([]byte("group\x00" + normName(req.GroupName) + "\x00" + strings.Join(members, ",")))
	entry := logstore.OutboxEntry{Account: req.Account, Op: logstore.OpNewGroup, TextSHA256: hex.EncodeToString(sum[:]),
		TextLen: utf8.RuneCountInString(req.Text), RequestedAt: s.now().Unix()}
	refuse := func(why string) Result {
		entry.Status, entry.Detail = "refused", why
		id, err := s.Store.AddOutbox(ctx, entry)
		if err != nil {
			s.logf("outbox write failed: %v", err)
		}
		s.logf("group %d refused: account=%s reason=%s", id, req.Account, why)
		return Result{Status: "refused", Detail: why, OutboxID: id}
	}
	if why := s.checkGroup(ctx, req, members, entry); why != "" {
		return refuse(why)
	}

	entry.Status = "sending"
	id, err := s.Store.AddOutbox(ctx, entry)
	if err != nil {
		return Result{Status: "failed", Detail: "could not record the request, so nothing was done: " + err.Error()}
	}
	start := time.Now()
	gjid, err := s.Transport.MakeGroup(ctx, req.Account, strings.TrimSpace(req.GroupName), members)
	if err != nil {
		detail := "WhatsApp did not confirm the group: " + err.Error()
		if ferr := s.Store.FinishOutbox(ctx, id, "failed", detail, 0); ferr != nil {
			s.logf("outbox update failed: %v", ferr)
		}
		s.logf("group %d failed: account=%s after %s", id, req.Account, time.Since(start).Round(time.Millisecond))
		return Result{Status: "failed", Detail: detail + ". It may or may not have been created; check WhatsApp on the phone before trying again.", OutboxID: id}
	}
	at := s.now()
	if err := s.Store.SetOutboxChat(ctx, id, gjid); err != nil {
		s.logf("outbox update failed: %v", err)
	}
	if err := s.Store.FinishOutbox(ctx, id, "sent", "", at.Unix()); err != nil {
		s.logf("outbox update failed: %v", err)
	}
	if err := s.Store.SetChatName(ctx, req.Account, gjid, strings.TrimSpace(req.GroupName)); err != nil {
		s.logf("group %d: created, but naming it in the log failed: %v", id, err)
	}
	s.Store.Event(ctx, req.Account, "group_created", fmt.Sprintf("outbox=%d members=%d", id, len(members)))
	s.logf("group %d created: account=%s members=%d in %s", id, req.Account, len(members), time.Since(start).Round(time.Millisecond))
	res := Result{Status: "created", OutboxID: id, ChatJID: gjid, ChatName: strings.TrimSpace(req.GroupName), Members: len(members), SentAt: at.Unix()}
	if strings.TrimSpace(req.Text) != "" {
		first := s.send(ctx, Request{Account: req.Account, ChatJID: gjid, ChatName: res.ChatName, Text: req.Text})
		if first.Status == "sent" {
			res.MsgID = first.MsgID
		} else {
			res.Detail = "the group was created, but the first message was not sent (" + first.Status + ": " + first.Detail + ")"
		}
	}
	return res
}

func (s *Sender) checkGroup(ctx context.Context, req Request, members []string, e logstore.OutboxEntry) string {
	if why := s.newChatsGate(ctx, req.Account); why != "" {
		return why
	}
	name := strings.TrimSpace(req.GroupName)
	switch {
	case name == "":
		return "the group needs a name"
	case utf8.RuneCountInString(name) > MaxGroupNameChars:
		return fmt.Sprintf("the group name is %d characters; WhatsApp allows %d", utf8.RuneCountInString(name), MaxGroupNameChars)
	case strings.ContainsRune(name, '\u2014') || strings.ContainsRune(req.Text, '\u2014'):
		return "the group name or first message has an em dash; the rule is none, so rewrite it without one and ask the owner again"
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "the group name must be one line"
	}
	if s.Policy.MaxChars > 0 && e.TextLen > s.Policy.MaxChars {
		return fmt.Sprintf("the first message is %d characters; the limit is %d", e.TextLen, s.Policy.MaxChars)
	}
	max := s.Policy.MaxGroupMembers
	if len(members) == 0 {
		return "the group needs at least one member besides the owner"
	}
	if max > 0 && len(members) > max {
		return fmt.Sprintf("%d members; at most %d can be added when the bridge creates a group", len(members), max)
	}
	for i, m := range members {
		if i > 0 && members[i-1] == m {
			return "a member is listed twice"
		}
		if logstore.ChatKind(m) != "direct" {
			return "members must be direct chats (one person each), not groups or other ids"
		}
		t, err := s.Store.SendTarget(ctx, req.Account, m)
		if err != nil {
			return "could not look a member up: " + err.Error()
		}
		if t == nil {
			return "member " + m + " is not a chat in the " + req.Account + " log; start a chat with them first"
		}
	}
	if why := s.underLimit(ctx, req.Account, logstore.OpNewGroup, s.Policy.NewGroupsPerDay, "new groups"); why != "" {
		return why
	}
	if s.Policy.DuplicateWindow > 0 {
		dup, err := s.Store.SameOpSince(ctx, req.Account, logstore.OpNewGroup, e.TextSHA256, s.now().Add(-s.Policy.DuplicateWindow).Unix())
		if err != nil {
			return "could not check for a double request: " + err.Error()
		}
		if dup {
			return "the same group was already created in the last " + s.Policy.DuplicateWindow.String() + "; not creating it twice"
		}
	}
	now := s.now()
	if s.Policy.Per10Min > 0 {
		n, err := s.Store.CountSends(ctx, req.Account, now.Add(-10*time.Minute).Unix())
		if err != nil {
			return "could not check the rate limit: " + err.Error()
		}
		if n >= s.Policy.Per10Min {
			return fmt.Sprintf("rate limit: %d messages from %s in the last 10 minutes (limit %d)", n, req.Account, s.Policy.Per10Min)
		}
	}
	return ""
}
