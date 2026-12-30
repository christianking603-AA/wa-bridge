// Package export reads WhatsApp's own "Export chat" files (a .txt, or a
// .zip with the .txt and the attachments) and adds the messages to the log.
//
// An export holds a chat's whole history as the phone has it, often years
// further back than the history sync. It has no message ids, so each
// message gets a stable made-up id (importing the same file twice changes
// nothing), and only messages OLDER than the oldest one WhatsApp delivered
// to the bridge for that chat are added: the export fills the gap before the
// log starts and never duplicates what the bridge already has.
//
// Nothing here logs message content.
package export

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	logstore "wabridge/internal/store"
)

// Line is one message from an export.
type Line struct {
	At         time.Time
	Sender     string
	Body       string
	Attachment string // file name the export names, if any
	Omitted    bool   // an attachment left out of the export ("<Media omitted>")
}

// Options for one import.
type Options struct {
	Account   string
	ChatJID   string
	Me        []string // the owner's name(s) as the export writes them
	DateOrder string   // "", "dmy", "mdy" or "ymd"; "" detects it
	Location  *time.Location
	MediaDir  string // the bridge's media folder
	Progress  func(int)
}

// Stats is what an import did.
type Stats struct {
	Lines           int
	Added           int
	AlreadyThere    int
	NewerThanLog    int // left out: the bridge already has this period
	System          int // "Messages are end-to-end encrypted" and the like
	AttachmentsKept int
	AttachmentsGone int // named in the export but not in the zip
	DateOrder       string
	Oldest, Newest  time.Time
}

// Read opens an export from a .zip or .txt held in memory.
func Read(data []byte) (txt []byte, files map[string]*zip.File, err error) {
	if !bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		return data, nil, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, nil, fmt.Errorf("not a readable zip: %w", err)
	}
	files = map[string]*zip.File{}
	var best *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		base := path.Base(f.Name)
		files[base] = f
		if strings.EqualFold(path.Ext(base), ".txt") {
			// iPhone: _chat.txt; Android: "WhatsApp Chat with ....txt".
			if best == nil || base == "_chat.txt" || strings.HasPrefix(base, "WhatsApp Chat") && path.Base(best.Name) != "_chat.txt" {
				best = f
			}
		}
	}
	if best == nil {
		return nil, nil, errors.New("the zip has no chat text file (_chat.txt or WhatsApp Chat with ....txt)")
	}
	rc, err := best.Open()
	if err != nil {
		return nil, nil, err
	}
	defer rc.Close()
	txt, err = io.ReadAll(io.LimitReader(rc, 512<<20))
	return txt, files, err
}

var (
	// [31/12/2023, 21:15:07] Name: text      (iPhone)
	iosLine = regexp.MustCompile(`^\[(\d{1,4})[./-](\d{1,2})[./-](\d{1,4}),? (\d{1,2})[:.](\d{2})(?:[:.](\d{2}))?(?: ?([AaPp])\.? ?[Mm]\.?)?\] (.*)$`)
	// 31/12/2023, 21:15 - Name: text          (Android)
	androidLine = regexp.MustCompile(`^(\d{1,4})[./-](\d{1,2})[./-](\d{1,4}),? (\d{1,2})[:.](\d{2})(?:[:.](\d{2}))?(?: ?([AaPp])\.? ?[Mm]\.?)? [-\x{2013}] (.*)$`)

	iosAttached     = regexp.MustCompile(`^<attached: (.+)>$`)
	androidAttached = regexp.MustCompile(`^(.+\.[A-Za-z0-9]{1,5}) \(file attached\)$`)
	omitted         = regexp.MustCompile(`(?i)^(<media omitted>|(image|video|audio|sticker|gif|document|contact card) omitted|<.+ omitted>)$`)
)

type raw struct {
	f    [3]string // date fields as written
	h, m int
	s    int
	ampm string
	rest string
}

// cleanLine removes the invisible marks exports put around names, times and
// attachments, and the narrow no-break spaces some phones put before AM/PM.
func cleanLine(s string) string {
	s = strings.TrimRight(s, "\r")
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u200e', '\u200f', '\u202a', '\u202b', '\u202c', '\u202d', '\u202e', '\ufeff':
			return -1
		case '\u202f', '\u00a0':
			return ' '
		}
		return r
	}, s)
}

// Parse reads an export's text. dateOrder "" detects day/month order from
// the dates themselves and fails if they cannot tell.
func Parse(txt []byte, dateOrder string, loc *time.Location) ([]Line, Stats, error) {
	var st Stats
	if loc == nil {
		loc = time.Local
	}
	var rows []raw
	for _, l := range strings.Split(string(txt), "\n") {
		l = cleanLine(l)
		m := iosLine.FindStringSubmatch(l)
		if m == nil {
			m = androidLine.FindStringSubmatch(l)
		}
		if m == nil {
			// A continuation of the previous message's text.
			if len(rows) > 0 {
				rows[len(rows)-1].rest += "\n" + l
			}
			continue
		}
		h, _ := strconv.Atoi(m[4])
		mi, _ := strconv.Atoi(m[5])
		sec, _ := strconv.Atoi(m[6])
		rows = append(rows, raw{f: [3]string{m[1], m[2], m[3]}, h: h, m: mi, s: sec, ampm: strings.ToLower(m[7]), rest: m[8]})
	}
	if len(rows) == 0 {
		return nil, st, errors.New("no messages found: is this a WhatsApp chat export?")
	}
	order := dateOrder
	if order == "" {
		order = detectOrder(rows)
		if order == "" {
			return nil, st, errors.New("cannot tell whether dates are day/month or month/day (every day in the file is 12 or less); pass --date-order dmy or mdy")
		}
	}
	st.DateOrder = order
	var out []Line
	for _, r := range rows {
		at, err := r.time(order, loc)
		if err != nil {
			return nil, st, err
		}
		st.Lines++
		sender, body, ok := strings.Cut(r.rest, ": ")
		if !ok || strings.TrimSpace(sender) == "" {
			st.System++
			continue
		}
		ln := Line{At: at, Sender: strings.TrimSpace(sender), Body: strings.TrimRight(body, "\n ")}
		first, more, _ := strings.Cut(ln.Body, "\n")
		first = strings.TrimSpace(first)
		switch {
		case iosAttached.MatchString(first):
			ln.Attachment = iosAttached.FindStringSubmatch(first)[1]
			ln.Body = strings.TrimSpace(more)
		case androidAttached.MatchString(first):
			ln.Attachment = androidAttached.FindStringSubmatch(first)[1]
			ln.Body = strings.TrimSpace(more)
		case omitted.MatchString(first):
			ln.Omitted = true
			ln.Body = strings.TrimSpace(more)
		}
		if st.Oldest.IsZero() || at.Before(st.Oldest) {
			st.Oldest = at
		}
		if at.After(st.Newest) {
			st.Newest = at
		}
		out = append(out, ln)
	}
	return out, st, nil
}

func detectOrder(rows []raw) string {
	if len(rows[0].f[0]) == 4 {
		return "ymd"
	}
	firstBig, secondBig := false, false
	for _, r := range rows {
		a, _ := strconv.Atoi(r.f[0])
		b, _ := strconv.Atoi(r.f[1])
		firstBig = firstBig || a > 12
		secondBig = secondBig || b > 12
	}
	switch {
	case firstBig && !secondBig:
		return "dmy"
	case secondBig && !firstBig:
		return "mdy"
	}
	return ""
}

func (r raw) time(order string, loc *time.Location) (time.Time, error) {
	n := [3]int{}
	for i, s := range r.f {
		n[i], _ = strconv.Atoi(s)
	}
	var y, mo, d int
	switch order {
	case "dmy":
		d, mo, y = n[0], n[1], n[2]
	case "mdy":
		mo, d, y = n[0], n[1], n[2]
	case "ymd":
		y, mo, d = n[0], n[1], n[2]
	default:
		return time.Time{}, fmt.Errorf("unknown date order %q (use dmy, mdy or ymd)", order)
	}
	if y < 100 {
		y += 2000
	}
	h := r.h
	switch r.ampm {
	case "a":
		if h == 12 {
			h = 0
		}
	case "p":
		if h < 12 {
			h += 12
		}
	}
	if mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || r.m > 59 || r.s > 59 {
		return time.Time{}, fmt.Errorf("a date in the file does not read as %s; try the other --date-order", order)
	}
	return time.Date(y, time.Month(mo), d, h, r.m, r.s, 0, loc), nil
}

// kindOf maps an attachment's file name to a log kind.
func kindOf(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	up := strings.ToUpper(name)
	switch ext {
	case ".jpg", ".jpeg", ".png", ".heic":
		return "image"
	case ".webp":
		return "sticker"
	case ".mp4", ".mov", ".3gp":
		if strings.Contains(up, "GIF") {
			return "gif"
		}
		return "video"
	case ".opus":
		return "voice"
	case ".ogg", ".m4a", ".mp3", ".aac", ".amr", ".wav":
		if strings.HasPrefix(up, "PTT-") || strings.Contains(up, "-AUDIO-") || strings.HasPrefix(up, "AUD-") && ext == ".opus" {
			return "voice"
		}
		return "audio"
	case ".vcf":
		return "contact"
	}
	return "document"
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}

// Import adds an export's messages to the log.
func Import(ctx context.Context, st *logstore.Store, lines []Line, files map[string]*zip.File, o Options, s *Stats) error {
	kind := logstore.ChatKind(o.ChatJID)
	if kind != "direct" && kind != "group" {
		return errors.New("the chat must be a direct chat or a group")
	}
	oldest, err := st.OldestRealMessage(ctx, o.Account, o.ChatJID)
	if err != nil {
		return err
	}
	me := map[string]bool{}
	for _, n := range o.Me {
		me[logstore.NormName(n)] = true
	}
	isMe := func(name string) bool { return me[logstore.NormName(name)] || st.IsOwnName(name) }
	mediaDir := filepath.Join(o.MediaDir, o.Account, "export", safeName(o.ChatJID))
	seen := map[string]int{}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].At.Before(lines[j].At) })
	for i, ln := range lines {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ts := ln.At.Unix()
		if oldest > 0 && ts >= oldest {
			s.NewerThanLog++
			continue
		}
		key := fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%s\x00%s", o.Account, o.ChatJID, ts, ln.Sender, ln.Body, ln.Attachment)
		seen[key]++
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", key, seen[key])))
		m := &logstore.Message{Account: o.Account, ChatJID: o.ChatJID, MsgID: "export-" + hex.EncodeToString(sum[:10]),
			SenderName: ln.Sender, IsGroup: kind == "group", FromMe: isMe(ln.Sender), TS: ts, Kind: "text", Body: ln.Body,
			Source: "export", ImportLabel: "whatsapp-export"}
		if kind == "direct" && !m.FromMe {
			m.SenderJID = o.ChatJID
		}
		switch {
		case ln.Attachment != "":
			m.Kind = kindOf(ln.Attachment)
			m.FileName = ln.Attachment
			m.Mime = mime.TypeByExtension(strings.ToLower(filepath.Ext(ln.Attachment)))
			m.MediaStatus = "skipped: not in the export"
			if f := files[ln.Attachment]; f != nil {
				p, size, sha, fresh, err := keep(f, mediaDir, m.MsgID)
				if err != nil {
					return fmt.Errorf("saving an attachment: %w", err)
				}
				m.MediaPath, m.MediaSize, m.MediaSHA256, m.MediaStatus = p, size, sha, "saved"
				if fresh {
					s.AttachmentsKept++
				}
			} else {
				s.AttachmentsGone++
			}
		case ln.Omitted:
			m.Kind, m.MediaStatus = "other", "skipped: left out of the export"
		}
		res, err := st.UpsertMessage(ctx, m)
		if err != nil {
			return err
		}
		if res == logstore.Unchanged {
			s.AlreadyThere++
		} else {
			s.Added++
		}
		if o.Progress != nil && (i+1)%1000 == 0 {
			o.Progress(i + 1)
		}
	}
	return st.RecomputeChat(ctx, o.Account, o.ChatJID)
}

// keep copies one attachment out of the zip into the bridge's media folder.
// fresh is false when an earlier import already copied it.
func keep(f *zip.File, dir, msgID string) (p string, size int64, sha string, fresh bool, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, "", false, err
	}
	p = filepath.Join(dir, msgID+strings.ToLower(filepath.Ext(f.Name)))
	if old, err := os.Open(p); err == nil {
		h := sha256.New()
		n, err := io.Copy(h, old)
		old.Close()
		if err == nil && uint64(n) == f.UncompressedSize64 {
			return p, n, hex.EncodeToString(h.Sum(nil)), false, nil
		}
	}
	rc, err := f.Open()
	if err != nil {
		return "", 0, "", false, err
	}
	defer rc.Close()
	tmp := p + ".part"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, "", false, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(rc, 2<<30))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		os.Remove(tmp)
		return "", 0, "", false, err
	}
	return p, n, hex.EncodeToString(h.Sum(nil)), true, nil
}
