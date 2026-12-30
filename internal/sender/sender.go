// Package sender is the bridge's only way out: it sends one WhatsApp message
// that the owner asked for and approved in Claude: text (version 2) or a file
// with an optional caption (version 4, see files.go). Every check
// runs here, in the bridge process that holds the WhatsApp keys, so nothing
// in front of it (the connector, the socket) can skip them.
//
// Nothing here sends on its own: no schedule, no trigger, no automatic reply.
// A message goes out only when a request arrives on the local socket.
package sender

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	logstore "wabridge/internal/store"
)

// Request is one message the owner approved.
type Request struct {
	Account  string `json:"account"`
	ChatJID  string `json:"chat_jid"`
	ChatName string `json:"chat_name"`
	Text     string `json:"text"` // the message, or a file's caption (may be empty then)
	ReplyTo  string `json:"reply_to_msg_id,omitempty"`

	// Version 4: a file. At most one of File (a name in the send-out
	// folder, with its fingerprint) and Forward (an attachment in the log).
	File            string      `json:"file,omitempty"`
	FileFingerprint string      `json:"file_fingerprint,omitempty"`
	Forward         *ForwardRef `json:"forward,omitempty"`
	SendAs          string      `json:"send_as,omitempty"` // auto (default) or document
	VoiceNote       bool        `json:"voice_note,omitempty"`

	// Op "files" lists the send-out folder instead of sending anything.
	// Ops "lookup", "new_chat" and "new_group" are in newchats.go.
	Op string `json:"op,omitempty"`

	// New chats and groups (newchats.go).
	Phone     string   `json:"phone,omitempty"`      // lookup and new_chat: full number with country code
	GroupName string   `json:"group_name,omitempty"` // new_group
	Members   []string `json:"members,omitempty"`    // new_group: chat ids of direct chats in the log
}

// IsFile reports whether the request sends a file.
func (r Request) IsFile() bool { return r.File != "" || r.Forward != nil }

// Result says what happened. Detail never holds the message text.
type Result struct {
	Status   string `json:"status"` // sent, refused, failed
	Detail   string `json:"detail,omitempty"`
	OutboxID int64  `json:"outbox_id,omitempty"`
	MsgID    string `json:"msg_id,omitempty"`
	SentAt   int64  `json:"sent_at,omitempty"`
	ChatName string `json:"chat_name,omitempty"`
	FileKind string `json:"file_kind,omitempty"`

	Files []OutboxFile `json:"files,omitempty"` // op "files"

	ChatJID string  `json:"chat_jid,omitempty"` // new_group: the group's id
	Lookup  *Lookup `json:"lookup,omitempty"`   // op "lookup"
	Members int     `json:"members,omitempty"`  // new_group: members added
}

// Policy holds the sending limits.
type Policy struct {
	Per10Min        int
	PerDay          int
	MaxChars        int
	AllowGroups     bool
	AllowNewChats   bool // first messages to new numbers (still needs the new chats switch)
	DuplicateWindow time.Duration

	// New chats and groups, per number. Messaging strangers and creating
	// groups are what WhatsApp watches most closely on linked devices.
	LookupsPerDay   int
	NewChatsPerDay  int
	NewGroupsPerDay int
	MaxGroupMembers int
}

// DefaultPolicy: 10 per 10 minutes and 60 a day per number, groups allowed.
// New chats and groups: 20 lookups, 5 new chats and 2 new groups a day per
// number, at most 20 members per new group, and only while the owner has
// switched new chats on.
func DefaultPolicy() Policy {
	return Policy{Per10Min: 10, PerDay: 60, MaxChars: 4000, AllowGroups: true, AllowNewChats: true, DuplicateWindow: 10 * time.Minute,
		LookupsPerDay: 20, NewChatsPerDay: 5, NewGroupsPerDay: 2, MaxGroupMembers: 20}
}

// Outgoing is a checked message, ready for the transport.
type Outgoing struct {
	Account string
	ChatJID string
	Text    string
	MsgID   string
	QuoteID string
	Quote   *logstore.QuotedMessage
	File    *Attachment // nil for a text message; Text is then the caption
}

// Sent is what the transport reports back.
type Sent struct {
	At        time.Time
	SenderJID string // The owner's own id on that account, for the log
}

// Transport sends a checked message. The WhatsApp one is in whatsapp.go; tests use a fake.
type Transport interface {
	Connected(account string) bool
	NewMessageID(account string) (string, error)
	Send(ctx context.Context, o Outgoing) (Sent, error)
	// Lookup checks whether a number has WhatsApp (nothing is sent to it).
	Lookup(ctx context.Context, account, digits string) (Lookup, error)
	// MakeGroup creates a group and returns its chat id.
	MakeGroup(ctx context.Context, account, name string, members []string) (string, error)
}

// Sender runs the checks and records every request in the outbox.
type Sender struct {
	Store     *logstore.Store
	Transport Transport
	Policy    Policy
	Accounts  []string
	Log       *log.Logger
	Now       func() time.Time
	OutboxDir string // the send-out folder the owner drops files into
	DataDir   string // the bridge's data folder (forwarded attachments, sent copies)

	mu sync.Mutex // one send at a time, so the rate limits cannot race
}

func (s *Sender) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Send checks a request and, if every check passes, sends it.
func (s *Sender) Send(ctx context.Context, req Request) Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.send(ctx, req)
}

func (s *Sender) send(ctx context.Context, req Request) Result {
	newChat := req.Op == logstore.OpNewChat
	sum := sha256.Sum256([]byte(req.Text))
	entry := logstore.OutboxEntry{
		Account: req.Account, ChatJID: req.ChatJID, TextSHA256: hex.EncodeToString(sum[:]),
		TextLen: utf8.RuneCountInString(req.Text), ReplyTo: req.ReplyTo, RequestedAt: s.now().Unix(),
	}
	if newChat {
		entry.Op = logstore.OpNewChat
	}
	var file *Attachment
	why := ""
	if newChat && req.IsFile() {
		why = "the first message to a new number is text only; send files once the chat exists"
	} else if req.IsFile() {
		file, why = s.loadFile(ctx, req)
		if file != nil {
			// A file and its caption together count as one message for
			// the double-send check.
			fs := sha256.Sum256([]byte("file\x00" + file.SHA256 + "\x00" + req.Text))
			entry.TextSHA256 = hex.EncodeToString(fs[:])
			entry.FileKind, entry.FileSHA256, entry.FileSize = file.Kind, file.SHA256, int64(len(file.Data))
		}
	}
	name := ""
	if why == "" && newChat {
		name, why = s.checkNewChat(ctx, req)
	}
	if why == "" {
		var n string
		n, why = s.check(ctx, req, entry, newChat)
		if n != "" {
			name = n
		}
	}
	if why != "" {
		entry.Status, entry.Detail = "refused", why
		id, err := s.Store.AddOutbox(ctx, entry)
		if err != nil {
			s.logf("outbox write failed: %v", err)
		}
		s.logf("send %d refused: account=%s op=%s file=%v reason=%s", id, req.Account, entry.Op, req.IsFile(), why)
		return Result{Status: "refused", Detail: why, OutboxID: id}
	}

	msgID, err := s.Transport.NewMessageID(req.Account)
	if err != nil {
		return Result{Status: "failed", Detail: "could not make a message id: " + err.Error()}
	}
	// The row goes in, with its WhatsApp id, before anything is sent: if
	// the bridge dies mid-send, the outbox still says a send was attempted.
	entry.Status, entry.MsgID = "sending", msgID
	id, err := s.Store.AddOutbox(ctx, entry)
	if err != nil {
		return Result{Status: "failed", Detail: "could not record the request, so nothing was sent: " + err.Error()}
	}
	var quote *logstore.QuotedMessage
	if req.ReplyTo != "" {
		quote, _ = s.Store.Quoted(ctx, req.Account, req.ChatJID, req.ReplyTo)
	}
	start := time.Now()
	sent, err := s.Transport.Send(ctx, Outgoing{Account: req.Account, ChatJID: req.ChatJID, Text: req.Text,
		MsgID: msgID, QuoteID: req.ReplyTo, Quote: quote, File: file})
	if err != nil {
		// Not retried: a retry could deliver twice. The owner decides.
		detail := "WhatsApp did not confirm the send: " + err.Error()
		if ferr := s.Store.FinishOutbox(ctx, id, "failed", detail, 0); ferr != nil {
			s.logf("outbox update failed: %v", ferr)
		}
		s.logf("send %d failed: account=%s msg=%s after %s", id, req.Account, msgID, time.Since(start).Round(time.Millisecond))
		return Result{Status: "failed", Detail: detail + ". It may or may not have arrived; check the chat on the phone before sending again.", OutboxID: id, MsgID: msgID}
	}
	at := sent.At
	if at.IsZero() {
		at = s.now()
	}
	if err := s.Store.FinishOutbox(ctx, id, "sent", "", at.Unix()); err != nil {
		s.logf("outbox update failed: %v", err)
	}
	// WhatsApp does not echo a device's own sends back to it, so the bridge
	// logs the message itself. It then counts as the owner's reply.
	m := &logstore.Message{Account: req.Account, ChatJID: req.ChatJID, MsgID: msgID, SenderJID: sent.SenderJID,
		IsGroup: strings.HasSuffix(req.ChatJID, "@g.us"), FromMe: true, TS: at.Unix(), Kind: "text",
		Body: req.Text, ReplyToID: req.ReplyTo, Source: "live"}
	if quote != nil {
		m.QuotedText = quote.Body
	}
	if file != nil {
		m.Kind, m.Mime, m.MediaSize, m.MediaSHA256 = file.Kind, file.Mime, int64(len(file.Data)), file.SHA256
		if file.Kind == "document" {
			m.FileName = file.FileName
		}
		m.MediaStatus = "skipped: copy not kept"
		if s.DataDir != "" {
			if p, err := SaveSentCopy(filepath.Join(s.DataDir, "media"), req.Account, msgID, file, at); err != nil {
				s.logf("send %d: sent, but keeping a copy failed: %v", id, err)
			} else {
				m.MediaPath, m.MediaStatus = p, "saved"
			}
		}
	}
	if _, err := s.Store.UpsertMessage(ctx, m); err != nil {
		s.logf("send %d: sent, but logging it failed: %v", id, err)
	}
	if newChat && name != "" {
		// Name the new chat now; the bridge renames it from the contact or
		// push name as soon as WhatsApp reports one.
		_ = s.Store.SetDirectName(ctx, req.Account, req.ChatJID, name, "lookup")
	}
	s.Store.Event(ctx, req.Account, "sent", fmt.Sprintf("outbox=%d msg=%s", id, msgID))
	kind := "text"
	if file != nil {
		kind = file.Kind
	}
	s.logf("send %d sent: account=%s kind=%s msg=%s in %s", id, req.Account, kind, msgID, time.Since(start).Round(time.Millisecond))
	return Result{Status: "sent", OutboxID: id, MsgID: msgID, SentAt: at.Unix(), ChatName: name, FileKind: entry.FileKind}
}

// check returns the chat's display name, or a reason to refuse. newChat is
// a first message to a number the log has never seen, already checked by
// checkNewChat.
func (s *Sender) check(ctx context.Context, req Request, e logstore.OutboxEntry, newChat bool) (string, string) {
	known := false
	for _, a := range s.Accounts {
		if a == req.Account {
			known = true
		}
	}
	if !known {
		return "", "account must be personal or work"
	}
	if strings.TrimSpace(req.Text) == "" && !req.IsFile() {
		return "", "the message is empty"
	}
	if s.Policy.MaxChars > 0 && e.TextLen > s.Policy.MaxChars {
		return "", fmt.Sprintf("the message is %d characters; the limit is %d", e.TextLen, s.Policy.MaxChars)
	}
	if strings.ContainsRune(req.Text, '\u2014') {
		return "", "the message has an em dash; the rule is none, so rewrite it without one and ask the owner again"
	}
	on, err := s.Store.SendingEnabled(ctx)
	if err != nil {
		return "", "could not read the sending switch: " + err.Error()
	}
	if !on {
		return "", "sending is switched off on the bridge (the owner turns it on with: sudo -u wabridge wa-bridge sending on)"
	}
	kind := logstore.ChatKind(req.ChatJID)
	switch {
	case req.ChatJID == "" || !strings.Contains(req.ChatJID, "@"):
		return "", "chat_jid must be a chat id from the WhatsApp read tools"
	case kind == "group" && !s.Policy.AllowGroups:
		return "", "sending to groups is not allowed"
	case kind != "direct" && kind != "group":
		return "", "only direct chats and groups can be sent to (not status, broadcast lists or channels)"
	case kind == "direct" && !strings.HasSuffix(req.ChatJID, "@lid") && !strings.HasSuffix(req.ChatJID, "@s.whatsapp.net"):
		return "", "unrecognised chat id"
	}
	t, err := s.Store.SendTarget(ctx, req.Account, req.ChatJID)
	if err != nil {
		return "", "could not look the chat up: " + err.Error()
	}
	if t == nil && !newChat {
		return "", "this chat is not in the " + req.Account + " log; to write to a new number, look it up and start a new chat instead"
	}
	if t != nil && newChat {
		return "", "this number is already in the " + req.Account + " chats; send an ordinary message instead"
	}
	name := ""
	if t != nil {
		var ok bool
		name, ok = matchName(req.ChatName, req.ChatJID, t.Names)
		if !ok {
			known := "none recorded"
			if len(t.Names) > 0 {
				known = strings.Join(t.Names, ", ")
			}
			return "", fmt.Sprintf("chat_name %q does not match this chat (known names: %s); check the chat before asking the owner again", req.ChatName, known)
		}
	}
	if req.ReplyTo != "" {
		q, err := s.Store.Quoted(ctx, req.Account, req.ChatJID, req.ReplyTo)
		if err != nil {
			return "", "could not look up the message to reply to: " + err.Error()
		}
		if q == nil {
			return "", "reply_to_msg_id is not a message in this chat"
		}
	}
	if !s.Transport.Connected(req.Account) {
		return "", "the " + req.Account + " number is not connected right now; nothing was queued"
	}
	now := s.now()
	if s.Policy.DuplicateWindow > 0 {
		dup, err := s.Store.SameTextSince(ctx, req.Account, req.ChatJID, e.TextSHA256, now.Add(-s.Policy.DuplicateWindow).Unix())
		if err != nil {
			return "", "could not check for a double send: " + err.Error()
		}
		if dup {
			return "", "the same message already went to this chat in the last " + s.Policy.DuplicateWindow.String() + "; not sending it twice"
		}
	}
	if s.Policy.Per10Min > 0 {
		n, err := s.Store.CountSends(ctx, req.Account, now.Add(-10*time.Minute).Unix())
		if err != nil {
			return "", "could not check the rate limit: " + err.Error()
		}
		if n >= s.Policy.Per10Min {
			return "", fmt.Sprintf("rate limit: %d messages from %s in the last 10 minutes (limit %d)", n, req.Account, s.Policy.Per10Min)
		}
	}
	if s.Policy.PerDay > 0 {
		n, err := s.Store.CountSends(ctx, req.Account, now.Add(-24*time.Hour).Unix())
		if err != nil {
			return "", "could not check the rate limit: " + err.Error()
		}
		if n >= s.Policy.PerDay {
			return "", fmt.Sprintf("rate limit: %d messages from %s in the last 24 hours (limit %d)", n, req.Account, s.Policy.PerDay)
		}
	}
	return name, ""
}

// loadFile loads the file a request names, or says why it cannot be sent.
func (s *Sender) loadFile(ctx context.Context, req Request) (*Attachment, string) {
	if req.File != "" && req.Forward != nil {
		return nil, "give either a file from the send-out folder or an attachment to forward, not both"
	}
	var a *Attachment
	var err error
	if req.File != "" {
		a, err = LoadOutboxFile(s.OutboxDir, req.File, req.FileFingerprint, req.SendAs, req.VoiceNote)
		if err != nil {
			return nil, err.Error()
		}
	} else {
		f := req.Forward
		known := false
		for _, acc := range s.Accounts {
			known = known || acc == f.Account
		}
		if !known || f.ChatJID == "" || f.MsgID == "" {
			return nil, "forward needs the account, chat and id of a message with an attachment, from the read tools"
		}
		w, status, ok, err := s.Store.MediaWorkFor(ctx, f.Account, f.ChatJID, f.MsgID)
		if err != nil {
			return nil, "could not look up the attachment: " + err.Error()
		}
		if !ok {
			return nil, "that message is not in the log or has no attachment"
		}
		if !strings.HasPrefix(status, "saved") || w.Path == "" {
			return nil, "that attachment is not saved on the bridge (" + status + "), so it cannot be forwarded"
		}
		if req.VoiceNote && w.Kind != "voice" {
			return nil, "only a voice note can be forwarded as a voice note"
		}
		a, err = LoadForward(s.DataDir, w.Path, w.Kind, w.Mime, w.FileName, req.SendAs)
		if err != nil {
			return nil, err.Error()
		}
	}
	if (a.Kind == "audio" || a.Kind == "voice") && strings.TrimSpace(req.Text) != "" {
		return nil, "WhatsApp does not show a caption on audio or voice notes; send the file without text, and the text as its own message"
	}
	return a, ""
}

// ListFiles lists the send-out folder.
func (s *Sender) ListFiles() Result {
	files, err := ListOutbox(s.OutboxDir)
	if err != nil {
		return Result{Status: "failed", Detail: err.Error()}
	}
	s.logf("listed the send-out folder: %d file(s)", len(files))
	return Result{Status: "ok", Files: files}
}

// matchName accepts the chat's name, any name its members go by in a direct
// chat, or, for a chat with no name at all, its id or number. Case and extra
// spaces do not matter.
func matchName(given, jid string, names []string) (string, bool) {
	g := normName(given)
	if g == "" {
		return "", false
	}
	for _, n := range names {
		if normName(n) == g {
			return n, true
		}
	}
	if len(names) == 0 {
		user := jid
		if i := strings.IndexByte(jid, '@'); i >= 0 {
			user = jid[:i]
		}
		if g == normName(jid) || g == user || strings.TrimPrefix(g, "+") == user {
			return jid, true
		}
	}
	return "", false
}

func normName(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func (s *Sender) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log.Printf("[sender] "+format, args...)
	}
}
