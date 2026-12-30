package sender

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// WhatsApp is the real transport. This file holds the bridge's one and only
// call that transmits a message, and its one upload of an approved file;
// internal/safety allows those two calls here and nowhere else, and still forbids read receipts, presence, typing,
// reactions, edits and deletes everywhere, this file included.
type WhatsApp struct {
	Clients map[string]*whatsmeow.Client
}

// Connected reports whether an account is linked and online to WhatsApp's servers.
func (w *WhatsApp) Connected(account string) bool {
	c := w.Clients[account]
	return c != nil && c.IsConnected() && c.IsLoggedIn()
}

// NewMessageID makes the id the message will carry.
func (w *WhatsApp) NewMessageID(account string) (string, error) {
	c := w.Clients[account]
	if c == nil {
		return "", errors.New("account not running")
	}
	return string(c.GenerateMessageID()), nil
}

// Send transmits one message: plain text, optionally quoting an earlier
// one, or a file with an optional caption. A file is encrypted and uploaded
// first (the one Upload call), then announced in the one SendMessage call.
func (w *WhatsApp) Send(ctx context.Context, o Outgoing) (Sent, error) {
	c := w.Clients[o.Account]
	if c == nil {
		return Sent{}, errors.New("account not running")
	}
	to, err := types.ParseJID(o.ChatJID)
	if err != nil {
		return Sent{}, err
	}
	own := w.ownJID(c, to)
	var ci *waE2E.ContextInfo
	if o.Quote != nil && o.QuoteID != "" {
		participant := o.Quote.SenderJID
		if o.Quote.FromMe {
			participant = own
		} else if participant == "" && !strings.HasSuffix(o.ChatJID, "@g.us") {
			participant = o.ChatJID
		}
		ci = &waE2E.ContextInfo{StanzaID: proto.String(o.QuoteID)}
		if participant != "" {
			ci.Participant = proto.String(participant)
		}
		if o.Quote.Kind == "text" && o.Quote.Body != "" {
			ci.QuotedMessage = &waE2E.Message{Conversation: proto.String(o.Quote.Body)}
		}
	}
	msg := &waE2E.Message{}
	switch {
	case o.File != nil:
		if msg, err = w.fileMessage(ctx, c, o, ci); err != nil {
			return Sent{}, err
		}
	case ci == nil:
		msg.Conversation = proto.String(o.Text)
	default:
		msg.ExtendedTextMessage = &waE2E.ExtendedTextMessage{Text: proto.String(o.Text), ContextInfo: ci}
	}
	resp, err := c.SendMessage(ctx, to, msg, whatsmeow.SendRequestExtra{ID: types.MessageID(o.MsgID), Timeout: 60 * time.Second})
	if err != nil {
		return Sent{}, err
	}
	return Sent{At: resp.Timestamp, SenderJID: own}, nil
}

// mediaType says which encryption keys WhatsApp expects for a kind of file.
func mediaType(kind string) whatsmeow.MediaType {
	switch kind {
	case "image":
		return whatsmeow.MediaImage
	case "video", "gif":
		return whatsmeow.MediaVideo
	case "audio", "voice":
		return whatsmeow.MediaAudio
	}
	return whatsmeow.MediaDocument
}

func (w *WhatsApp) fileMessage(ctx context.Context, c *whatsmeow.Client, o Outgoing, ci *waE2E.ContextInfo) (*waE2E.Message, error) {
	f := o.File
	uctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	up, err := c.Upload(uctx, f.Data, mediaType(f.Kind))
	if err != nil {
		return nil, errors.New("uploading the file failed, nothing was sent: " + err.Error())
	}
	var caption *string
	if strings.TrimSpace(o.Text) != "" {
		caption = proto.String(o.Text)
	}
	now := proto.Int64(time.Now().Unix())
	size := proto.Uint64(up.FileLength)
	u32 := func(v uint32) *uint32 {
		if v == 0 {
			return nil
		}
		return proto.Uint32(v)
	}
	m := &waE2E.Message{}
	switch f.Kind {
	case "image":
		m.ImageMessage = &waE2E.ImageMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: size,
			MediaKeyTimestamp: now, Mimetype: proto.String(f.Mime), Caption: caption,
			Width: u32(f.Width), Height: u32(f.Height), JPEGThumbnail: f.Thumb, ContextInfo: ci}
	case "video", "gif":
		m.VideoMessage = &waE2E.VideoMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: size,
			MediaKeyTimestamp: now, Mimetype: proto.String(f.Mime), Caption: caption, StreamingSidecar: up.StreamingSidecar,
			ContextInfo: ci}
		if f.Kind == "gif" {
			m.VideoMessage.GifPlayback = proto.Bool(true)
		}
	case "audio", "voice":
		m.AudioMessage = &waE2E.AudioMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: size,
			MediaKeyTimestamp: now, Mimetype: proto.String(f.Mime), Seconds: u32(f.Seconds), ContextInfo: ci}
		if f.Kind == "voice" {
			m.AudioMessage.PTT = proto.Bool(true)
		}
	default:
		m.DocumentMessage = &waE2E.DocumentMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: size,
			MediaKeyTimestamp: now, Mimetype: proto.String(f.Mime), FileName: proto.String(f.FileName),
			Title: proto.String(f.FileName), Caption: caption, ContextInfo: ci}
	}
	return m, nil
}

// ownJID is the owner's own id as the log records it in that kind of chat.
func (w *WhatsApp) ownJID(c *whatsmeow.Client, chat types.JID) string {
	if !c.Store.LID.IsEmpty() && chat.Server != types.DefaultUserServer {
		return c.Store.LID.ToNonAD().String()
	}
	if c.Store.ID != nil {
		return c.Store.ID.ToNonAD().String()
	}
	return ""
}

// Lookup asks WhatsApp's servers whether a phone number has WhatsApp. It is
// a directory query: nothing reaches the number's owner, and it does not
// start a chat. digits is the full number with country code, digits only.
func (w *WhatsApp) Lookup(ctx context.Context, account, digits string) (Lookup, error) {
	c := w.Clients[account]
	if c == nil {
		return Lookup{}, errors.New("account not running")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.IsOnWhatsApp(ctx, []string{digits})
	if err != nil {
		return Lookup{}, err
	}
	out := Lookup{Phone: "+" + digits}
	for _, r := range resp {
		if !r.IsIn {
			continue
		}
		out.OnWhatsApp = true
		out.ChatJID = r.JID.ToNonAD().String()
		if !r.PhoneNumber.IsEmpty() {
			out.PhoneJID = r.PhoneNumber.ToNonAD().String()
		} else {
			out.PhoneJID = types.NewJID(digits, types.DefaultUserServer).String()
		}
		if r.VerifiedName != nil && r.VerifiedName.Details != nil {
			out.BusinessName = r.VerifiedName.Details.GetVerifiedName()
		}
		for _, j := range []types.JID{r.JID, r.PhoneNumber} {
			if j.IsEmpty() || out.SavedName != "" {
				continue
			}
			if ci, err := c.Store.Contacts.GetContact(ctx, j.ToNonAD()); err == nil && ci.Found {
				out.SavedName = firstNonEmpty(ci.FullName, ci.FirstName)
				out.PushName = ci.PushName
			}
		}
		break
	}
	return out, nil
}

// MakeGroup creates a group with the given members (chat ids of direct
// chats) and returns its id. This is the bridge's one CreateGroup call;
// internal/safety allows it here and nowhere else. WhatsApp adds the owner
// as admin and tells each member they were added.
func (w *WhatsApp) MakeGroup(ctx context.Context, account, name string, members []string) (string, error) {
	c := w.Clients[account]
	if c == nil {
		return "", errors.New("account not running")
	}
	var parts []types.JID
	for _, m := range members {
		j, err := types.ParseJID(m)
		if err != nil {
			return "", err
		}
		j = j.ToNonAD()
		// Prefer the phone-number id where the session knows it: group
		// creation is most reliable with those.
		if j.Server == types.HiddenUserServer {
			if pn, err := c.Store.LIDs.GetPNForLID(ctx, j); err == nil && !pn.IsEmpty() {
				j = pn.ToNonAD()
			}
		}
		parts = append(parts, j)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	info, err := c.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: parts})
	if err != nil {
		return "", err
	}
	return info.JID.ToNonAD().String(), nil
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
