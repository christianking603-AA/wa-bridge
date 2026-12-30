package msgparse

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestParseKinds(t *testing.T) {
	cases := []struct {
		name    string
		msg     *waE2E.Message
		kind    string
		body    string
		media   bool
		skip    bool
		replyTo string
	}{
		{"plain", &waE2E.Message{Conversation: proto.String("hi")}, "text", "hi", false, false, ""},
		{"reply", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("yes"),
			ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("Q1"),
				QuotedMessage: &waE2E.Message{Conversation: proto.String("Thursday?")}},
		}}, "text", "yes", false, false, "Q1"},
		{"voice", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true), Mimetype: proto.String("audio/ogg")}}, "voice", "", true, false, ""},
		{"audio", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{}}, "audio", "", true, false, ""},
		{"image", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("look")}}, "image", "look", true, false, ""},
		{"gif", &waE2E.Message{VideoMessage: &waE2E.VideoMessage{GifPlayback: proto.Bool(true)}}, "gif", "", true, false, ""},
		{"doc", &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("offer.pdf")}}, "document", "", true, false, ""},
		{"reaction", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("+1"),
			Key: &waCommon.MessageKey{ID: proto.String("T1")}}}, "reaction", "+1", false, false, ""},
		{"poll", &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{Name: proto.String("Lunch?"),
			Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Yes")}, {OptionName: proto.String("No")}}}},
			"poll", "Lunch? [Yes | No]", false, false, ""},
		{"key distribution", &waE2E.Message{SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{}}, "", "", false, true, ""},
		{"nil", nil, "", "", false, true, ""},
	}
	for _, c := range cases {
		p := Parse(c.msg)
		if p.Skip != c.skip || p.Kind != c.kind || p.Body != c.body || (p.Media != nil) != c.media || p.ReplyToID != c.replyTo {
			t.Errorf("%s: got kind=%q body=%q media=%v skip=%v reply=%q", c.name, p.Kind, p.Body, p.Media != nil, p.Skip, p.ReplyToID)
		}
	}
}

func TestQuotedTextAndFileName(t *testing.T) {
	p := Parse(&waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("ok"),
		ContextInfo: &waE2E.ContextInfo{QuotedMessage: &waE2E.Message{Conversation: proto.String("Thursday?")}},
	}})
	if p.QuotedText != "Thursday?" {
		t.Errorf("quoted %q", p.QuotedText)
	}
	d := Parse(&waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Title: proto.String("Contract")}})
	if d.FileName != "Contract" {
		t.Errorf("title fallback %q", d.FileName)
	}
}

func TestRevokeAndEdit(t *testing.T) {
	rev := Parse(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M1")}}})
	if rev.Kind != "revoke" || rev.RevokeID != "M1" {
		t.Errorf("revoke %+v", rev)
	}
	ed := Parse(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M2")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("fixed")}}})
	if ed.Kind != "edit" || ed.EditID != "M2" || ed.Body != "fixed" {
		t.Errorf("edit %+v", ed)
	}
	other := Parse(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum()}})
	if !other.Skip {
		t.Errorf("other protocol messages are plumbing: %+v", other)
	}
}

func TestMediaRoundTrip(t *testing.T) {
	p := Parse(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{DirectPath: proto.String("/v/t62/x"), Mimetype: proto.String("image/jpeg")}})
	b, err := proto.Marshal(p.Media)
	if err != nil {
		t.Fatal(err)
	}
	m, err := DecodeMedia(p.MediaKind, b)
	if err != nil {
		t.Fatal(err)
	}
	if m.(*waE2E.ImageMessage).GetDirectPath() != "/v/t62/x" {
		t.Error("round trip lost the direct path")
	}
	if _, err := DecodeMedia("bogus", b); err == nil {
		t.Error("unknown kind must fail")
	}
}
