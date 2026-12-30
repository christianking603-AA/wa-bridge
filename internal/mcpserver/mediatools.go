package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wabridge/internal/media"
	logstore "wabridge/internal/store"
)

// Media tools. The read connector never opens an original attachment: it
// serves what the offline media worker made of it (transcripts, document
// text, preview pictures). To have something handled first it drops a
// request file for the worker, which is the only thing it can write.

const (
	mediaTextChunk   = 30000   // characters of document text per call
	maxImageBytes    = 900_000 // per preview
	maxImagesPerCall = 4
)

var mediaKindProp = map[string]any{"type": "string",
	"enum":        []string{"any", "image", "video", "voice", "audio", "document", "sticker", "gif", "video-note"},
	"description": "Only this kind. voice is a recorded voice note; audio is a sent audio file such as an MP3."}

func mediaToolDefs() []map[string]any {
	return []map[string]any{
		tool("whatsapp_list_media", "List WhatsApp photos, voice notes and files",
			"Attachments (photos, videos, voice notes, audio files, documents, stickers), newest first, with whether each was "+
				"downloaded and handled, and the start of any transcript or document text. Use whatsapp_media with an id to open one.",
			map[string]any{
				"account": accountProp, "since": sinceProp,
				"chat":   map[string]any{"type": "string", "description": "A chat id, to list one chat's attachments."},
				"before": map[string]any{"type": "string", "description": "Only attachments before this time (ISO time or date)."},
				"kind":   mediaKindProp,
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
			}),
		tool("whatsapp_media", "Open a WhatsApp photo, voice note or file",
			"Opens one attachment. Photos and stickers come back as pictures. Voice notes, audio files (MP3, M4A, OGG) and "+
				"videos (MP4) come back as a transcript, and videos also as a few still frames. PDFs, Word, Excel, PowerPoint "+
				"and text files come back as their text plus pictures of the first pages. Long text comes in parts: pass "+
				"offset to read on. If the attachment has not been handled yet, it is moved to the front of the queue and "+
				"this call waits up to wait_seconds for the result.",
			map[string]any{
				"account": accountProp,
				"chat":    map[string]any{"type": "string", "description": "Chat id of the message."},
				"id":      map[string]any{"type": "string", "description": "Message id, from another tool's results."},
				"offset":  map[string]any{"type": "integer", "minimum": 0, "description": "Character offset into long document text or transcripts."},
				"pictures": map[string]any{"type": "boolean", "default": true,
					"description": "Include the preview pictures. Set false to get only the text."},
				"wait_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 55, "default": 40},
			}, "account", "chat", "id"),
	}
}

type mediaArgs struct {
	Account     string `json:"account"`
	Chat        string `json:"chat"`
	ID          string `json:"id"`
	Since       string `json:"since"`
	Before      string `json:"before"`
	Kind        string `json:"kind"`
	Limit       int    `json:"limit"`
	Offset      int    `json:"offset"`
	Pictures    *bool  `json:"pictures"`
	WaitSeconds *int   `json:"wait_seconds"`
}

func (s *Server) listMedia(ctx context.Context, raw json.RawMessage) (string, error) {
	var a mediaArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	accs, err := toolArgs{Account: a.Account}.accounts()
	if err != nil {
		return "", err
	}
	since, err := s.parseSince(a.Since, "30d")
	if err != nil {
		return "", err
	}
	q := logstore.MediaQuery{Accounts: accs, ChatJID: a.Chat, Since: since.Unix(), Limit: orDefault(a.Limit, 50)}
	if a.Before != "" {
		t, err := s.parseSince(a.Before, "")
		if err != nil {
			return "", err
		}
		q.Before = t.Unix()
	}
	if a.Kind != "" && a.Kind != "any" {
		q.Kinds = []string{a.Kind}
	}
	items, err := s.Store.ListMedia(ctx, q)
	if err != nil {
		return "", err
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		o := map[string]any{"account": it.Account, "chat": it.ChatJID, "id": it.MsgID, "time": s.fmtTS(it.TS), "kind": it.Kind,
			"attachment": downloadState(it.Download)}
		if it.ChatName != "" {
			o["chat_name"] = it.ChatName
		}
		if it.FromMe {
			o["from"] = "me"
		} else if it.SenderName != "" {
			o["from"] = it.SenderName
		}
		for k, v := range map[string]string{"file": it.FileName, "caption": it.Caption} {
			if v != "" {
				o[k] = v
			}
		}
		if it.Size > 0 {
			o["size"] = humanSize(it.Size)
		}
		if it.DurationS > 0 {
			o["seconds"] = int(it.DurationS + 0.5)
		}
		if it.Pages > 0 {
			o["pages"] = it.Pages
		}
		if it.Status != "" {
			o["handled"] = handledState(it.Status)
		}
		if it.Text != "" {
			o[textKey(it.TextKind)+"_start"] = clip(it.Text, 300)
		}
		if it.Previews > 0 {
			o["pictures"] = it.Previews
		}
		out = append(out, o)
	}
	return s.render(map[string]any{"since": s.fmtTS(since.Unix()), "count": len(out), "attachments": out})
}

// openMedia answers whatsapp_media with a text block and preview pictures.
func (s *Server) openMedia(ctx context.Context, raw json.RawMessage) ([]map[string]any, error) {
	var a mediaArgs
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Account != "personal" && a.Account != "work" {
		return nil, errors.New("account must be personal or work")
	}
	if a.Chat == "" || a.ID == "" {
		return nil, errors.New("chat and id are required")
	}
	if !s.Store.HasMedia {
		return nil, errors.New("the bridge has not been updated for media yet")
	}
	w, dl, ok, err := s.Store.MediaWorkFor(ctx, a.Account, a.Chat, a.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("no photo, recording or file with that id in this chat")
	}
	wait := 40
	if a.WaitSeconds != nil {
		wait = *a.WaitSeconds
	}
	if wait < 0 {
		wait = 0
	}
	if wait > 55 {
		wait = 55
	}
	t, err := s.Store.GetMediaText(ctx, a.Account, a.Chat, a.ID)
	if err != nil {
		return nil, err
	}
	pending := t == nil && (strings.HasPrefix(dl, "saved") || dl == "pending")
	if pending {
		if s.DataDir != "" {
			if err := media.WriteRequest(s.DataDir, media.Request{Account: a.Account, ChatJID: a.Chat, MsgID: a.ID}); err != nil && s.Log != nil {
				s.Log.Printf("media request: %v", err)
			}
		}
		deadline := time.Now().Add(time.Duration(wait) * time.Second)
		for t == nil && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(1500 * time.Millisecond):
			}
			if t, err = s.Store.GetMediaText(ctx, a.Account, a.Chat, a.ID); err != nil {
				return nil, err
			}
		}
		_, dl, _, _ = s.Store.MediaWorkFor(ctx, a.Account, a.Chat, a.ID)
	}
	meta := map[string]any{"account": w.Account, "chat": w.ChatJID, "id": w.MsgID, "kind": w.Kind,
		"time": s.fmtTS(w.TS), "attachment": downloadState(dl)}
	if w.FileName != "" {
		meta["file"] = w.FileName
	}
	if w.Mime != "" {
		meta["type"] = w.Mime
	}
	if w.Size > 0 {
		meta["size"] = humanSize(w.Size)
	}
	if strings.HasPrefix(dl, "failed") || strings.HasPrefix(dl, "skipped") || strings.HasPrefix(dl, "imported") {
		meta["why_not_saved"] = notSavedReason(dl)
	}
	var blocks []map[string]any
	switch {
	case t == nil && (strings.HasPrefix(dl, "saved") || dl == "pending"):
		meta["handled"] = "not yet"
		meta["note"] = "Moved to the front of the queue. Ask again in a minute; long recordings and big files take longer."
	case t == nil:
		meta["handled"] = "no"
	default:
		meta["handled"] = handledState(t.Status)
		if t.Language != "" {
			meta["language"] = t.Language
		}
		if t.DurationS > 0 {
			meta["seconds"] = int(t.DurationS + 0.5)
		}
		if t.Pages > 0 {
			meta["pages"] = t.Pages
		}
		if t.Text != "" {
			r := []rune(t.Text)
			off := a.Offset
			if off > len(r) {
				off = len(r)
			}
			end := off + mediaTextChunk
			if end > len(r) {
				end = len(r)
			}
			meta[textKey(t.TextKind)] = string(r[off:end])
			if off > 0 || end < len(r) {
				meta["text_part"] = fmt.Sprintf("characters %d to %d of %d", off, end, len(r))
			}
			if end < len(r) {
				meta["next_offset"] = end
			}
		}
		if a.Pictures == nil || *a.Pictures {
			blocks = s.previewBlocks(t.Previews)
			if len(t.Previews) > 0 && len(blocks) == 0 {
				meta["pictures"] = "could not be read"
			}
		}
	}
	text, err := s.render(meta)
	if err != nil {
		return nil, err
	}
	return append([]map[string]any{{"type": "text", "text": text}}, blocks...), nil
}

func (s *Server) previewBlocks(previews []string) []map[string]any {
	if s.DataDir == "" {
		return nil
	}
	root := media.DerivedDir(s.DataDir)
	var out []map[string]any
	for _, p := range previews {
		if len(out) >= maxImagesPerCall {
			break
		}
		clean := filepath.Clean(p)
		if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
			continue
		}
		full := filepath.Join(root, clean)
		fi, err := os.Stat(full)
		if err != nil || fi.Size() > maxImageBytes {
			continue
		}
		b, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		mt := "image/jpeg"
		if strings.HasSuffix(clean, ".png") {
			mt = "image/png"
		}
		out = append(out, map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(b), "mimeType": mt})
	}
	return out
}

func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("bad arguments: %v", err)
	}
	return nil
}

func downloadState(st string) string {
	switch {
	case strings.HasPrefix(st, "saved"):
		return "saved"
	case st == "pending":
		return "downloading"
	default:
		return "not saved"
	}
}

func notSavedReason(st string) string {
	l := strings.ToLower(st)
	switch {
	case strings.Contains(l, "larger than"):
		return "too large to keep (" + strings.TrimPrefix(st, "skipped: ") + ")"
	case strings.Contains(l, "404") || strings.Contains(l, "410") || strings.Contains(l, "403"):
		return "no longer on WhatsApp's servers; it is only on the phone, or the sender can send it again"
	case strings.HasPrefix(l, "imported"):
		return "the older log had no copy of this file"
	}
	return "the download failed"
}

func handledState(st string) string {
	switch {
	case st == "done":
		return "yes"
	case st == "empty":
		return "yes, but nothing to read or hear in it"
	case strings.HasPrefix(st, "waiting"):
		return "waiting: speech to text is not installed yet"
	case strings.HasPrefix(st, "unsupported"):
		return strings.TrimPrefix(st, "unsupported: ")
	default:
		return "failed (" + strings.TrimPrefix(st, "failed: ") + ")"
	}
}

func textKey(kind string) string {
	if kind == "transcript" {
		return "transcript"
	}
	return "document_text"
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
