// Package msgparse turns a decrypted WhatsApp message into the fields the
// log stores. It is pure: no network, no database.
package msgparse

import (
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// Parsed is the loggable content of one message.
type Parsed struct {
	Kind       string
	Body       string
	ReplyToID  string
	QuotedText string
	Mime       string
	FileName   string
	FileSize   int64

	// Media to download, if any. MediaKind names the protobuf type so the
	// job can be decoded later (see DecodeMedia).
	Media     proto.Message
	MediaKind string

	// Protocol actions on earlier messages.
	RevokeID   string // message deleted for everyone
	EditID     string // message edited; Body holds the new text
	ReactionTo string // for reactions: the message reacted to

	// Skip is true for messages with nothing to log (key distribution,
	// app-state key shares and similar plumbing).
	Skip bool
}

// Parse extracts the loggable content of m. m should already be unwrapped
// (whatsmeow's events.Message.Message is).
func Parse(m *waE2E.Message) Parsed {
	var p Parsed
	if m == nil {
		p.Skip = true
		return p
	}
	if pm := m.GetProtocolMessage(); pm != nil {
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			p.Kind = "revoke"
			p.RevokeID = pm.GetKey().GetID()
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			p.Kind = "edit"
			p.EditID = pm.GetKey().GetID()
			inner := Parse(pm.GetEditedMessage())
			p.Body = inner.Body
		default:
			p.Skip = true
		}
		return p
	}
	if r := m.GetReactionMessage(); r != nil {
		p.Kind = "reaction"
		p.Body = r.GetText()
		p.ReactionTo = r.GetKey().GetID()
		return p
	}

	switch {
	case m.GetConversation() != "":
		p.Kind = "text"
		p.Body = m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		e := m.GetExtendedTextMessage()
		p.Kind = "text"
		p.Body = e.GetText()
		p.setQuote(e.GetContextInfo())
	case m.GetImageMessage() != nil:
		x := m.GetImageMessage()
		p.Kind = "image"
		p.Body = x.GetCaption()
		p.Mime = x.GetMimetype()
		p.FileSize = int64(x.GetFileLength())
		p.Media, p.MediaKind = x, "image"
		p.setQuote(x.GetContextInfo())
	case m.GetVideoMessage() != nil:
		x := m.GetVideoMessage()
		p.Kind = "video"
		if x.GetGifPlayback() {
			p.Kind = "gif"
		}
		p.Body = x.GetCaption()
		p.Mime = x.GetMimetype()
		p.FileSize = int64(x.GetFileLength())
		p.Media, p.MediaKind = x, "video"
		p.setQuote(x.GetContextInfo())
	case m.GetPtvMessage() != nil:
		x := m.GetPtvMessage()
		p.Kind = "video-note"
		p.Mime = x.GetMimetype()
		p.FileSize = int64(x.GetFileLength())
		p.Media, p.MediaKind = x, "video"
		p.setQuote(x.GetContextInfo())
	case m.GetAudioMessage() != nil:
		x := m.GetAudioMessage()
		p.Kind = "audio"
		if x.GetPTT() {
			p.Kind = "voice"
		}
		p.Mime = x.GetMimetype()
		p.FileSize = int64(x.GetFileLength())
		p.Media, p.MediaKind = x, "audio"
		p.setQuote(x.GetContextInfo())
	case m.GetDocumentMessage() != nil:
		x := m.GetDocumentMessage()
		p.Kind = "document"
		p.Body = x.GetCaption()
		p.FileName = x.GetFileName()
		if p.FileName == "" {
			p.FileName = x.GetTitle()
		}
		p.Mime = x.GetMimetype()
		p.FileSize = int64(x.GetFileLength())
		p.Media, p.MediaKind = x, "document"
		p.setQuote(x.GetContextInfo())
	case m.GetStickerMessage() != nil:
		x := m.GetStickerMessage()
		p.Kind = "sticker"
		p.Mime = x.GetMimetype()
		p.FileSize = int64(x.GetFileLength())
		p.Media, p.MediaKind = x, "sticker"
		p.setQuote(x.GetContextInfo())
	case m.GetLocationMessage() != nil:
		x := m.GetLocationMessage()
		p.Kind = "location"
		p.Body = strings.TrimSpace(fmt.Sprintf("%s %s (%.6f, %.6f)", x.GetName(), x.GetAddress(), x.GetDegreesLatitude(), x.GetDegreesLongitude()))
		p.setQuote(x.GetContextInfo())
	case m.GetLiveLocationMessage() != nil:
		x := m.GetLiveLocationMessage()
		p.Kind = "location"
		p.Body = strings.TrimSpace(fmt.Sprintf("live location %s (%.6f, %.6f)", x.GetCaption(), x.GetDegreesLatitude(), x.GetDegreesLongitude()))
	case m.GetContactMessage() != nil:
		p.Kind = "contact"
		p.Body = m.GetContactMessage().GetDisplayName()
		p.FileName = "contact.vcf"
	case m.GetContactsArrayMessage() != nil:
		x := m.GetContactsArrayMessage()
		p.Kind = "contact"
		names := []string{}
		for _, c := range x.GetContacts() {
			names = append(names, c.GetDisplayName())
		}
		p.Body = strings.Join(names, ", ")
	case m.GetPollCreationMessage() != nil:
		p.Kind = "poll"
		p.Body = pollText(m.GetPollCreationMessage())
	case m.GetPollCreationMessageV2() != nil:
		p.Kind = "poll"
		p.Body = pollText(m.GetPollCreationMessageV2())
	case m.GetPollCreationMessageV3() != nil:
		p.Kind = "poll"
		p.Body = pollText(m.GetPollCreationMessageV3())
	case m.GetPollUpdateMessage() != nil:
		// A vote. The vote itself is encrypted; log that it happened.
		p.Kind = "poll-vote"
	case m.GetButtonsResponseMessage() != nil:
		p.Kind = "text"
		p.Body = m.GetButtonsResponseMessage().GetSelectedDisplayText()
	case m.GetListResponseMessage() != nil:
		p.Kind = "text"
		p.Body = m.GetListResponseMessage().GetTitle()
	case m.GetTemplateMessage() != nil || m.GetInteractiveMessage() != nil:
		p.Kind = "business"
		p.Body = businessText(m)
	case m.GetSenderKeyDistributionMessage() != nil:
		// Group key plumbing with no content of its own.
		p.Skip = true
	default:
		p.Kind = "other"
	}
	return p
}

func (p *Parsed) setQuote(ci *waE2E.ContextInfo) {
	if ci == nil {
		return
	}
	p.ReplyToID = ci.GetStanzaID()
	if q := ci.GetQuotedMessage(); q != nil {
		inner := Parse(q)
		p.QuotedText = inner.Body
	}
}

type pollLike interface {
	GetName() string
	GetOptions() []*waE2E.PollCreationMessage_Option
}

func pollText(x pollLike) string {
	opts := []string{}
	for _, o := range x.GetOptions() {
		opts = append(opts, o.GetOptionName())
	}
	if len(opts) == 0 {
		return x.GetName()
	}
	return x.GetName() + " [" + strings.Join(opts, " | ") + "]"
}

func businessText(m *waE2E.Message) string {
	if t := m.GetTemplateMessage(); t != nil {
		if h := t.GetHydratedTemplate(); h != nil {
			return h.GetHydratedContentText()
		}
	}
	if i := m.GetInteractiveMessage(); i != nil {
		return i.GetBody().GetText()
	}
	return ""
}

// DecodeMedia turns a stored media job back into a downloadable message.
func DecodeMedia(kind string, data []byte) (proto.Message, error) {
	var m proto.Message
	switch kind {
	case "image":
		m = &waE2E.ImageMessage{}
	case "video":
		m = &waE2E.VideoMessage{}
	case "audio":
		m = &waE2E.AudioMessage{}
	case "document":
		m = &waE2E.DocumentMessage{}
	case "sticker":
		m = &waE2E.StickerMessage{}
	default:
		return nil, fmt.Errorf("unknown media kind %q", kind)
	}
	if err := proto.Unmarshal(data, m); err != nil {
		return nil, err
	}
	return m, nil
}
