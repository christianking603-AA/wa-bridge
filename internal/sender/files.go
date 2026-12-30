package sender

// Version 4: sending a file. A file comes from one of two places only:
//
//   - the send-out folder (/srv/wa-bridge-outbox): the owner drops a file there,
//     Claude lists it, shows the owner its name, size and fingerprint, and sends
//     it after they approve. The send must quote the fingerprint, so a file
//     swapped after the owner saw it is refused.
//   - an attachment already in the log (forwarding): a photo, voice note,
//     video or document the bridge saved, sent on to another chat.
//
// Nothing else on the machine can be sent: no paths, no symlinks, no
// subfolders, nothing from the bridge's own folders except saved media.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // decode PNG photos
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Size limits. WhatsApp itself accepts more for documents, but the bridge
// holds a file in memory while it encrypts and uploads it.
const (
	MaxImageBytes = 16 << 20
	MaxMediaBytes = 64 << 20  // video and audio
	MaxDocBytes   = 100 << 20 // documents
	// FingerprintLen is how many hex characters of the file's SHA-256 the
	// send must quote.
	FingerprintLen = 12
	maxListed      = 200
)

// ForwardRef names an attachment in the log.
type ForwardRef struct {
	Account string `json:"account"`
	ChatJID string `json:"chat_jid"`
	MsgID   string `json:"msg_id"`
}

// OutboxFile is one file in the send-out folder, as Claude sees it.
type OutboxFile struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Modified    int64  `json:"modified"`
	SendsAs     string `json:"sends_as,omitempty"` // image, video, audio, voice, document
	Problem     string `json:"problem,omitempty"`  // why it cannot be sent as it is
}

// Attachment is a loaded file, ready for the transport.
type Attachment struct {
	Data     []byte
	SHA256   string // hex, whole file
	Kind     string // image, video, gif, audio, voice, document
	Mime     string
	FileName string
	Width    uint32
	Height   uint32
	Seconds  uint32
	Thumb    []byte // small JPEG, images only
}

// readRegular opens a file without following links and returns its bytes.
// It refuses anything that is not a plain file with one name, and, when
// owner >= 0, a file someone else owns.
func readRegular(path string, max int64, owner int) ([]byte, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, errors.New("it is a link, not a file; copy the real file into the folder")
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, errors.New("no such file")
		}
		if errors.Is(err, os.ErrPermission) {
			return nil, nil, errors.New("the bridge cannot read it (make it group-readable: chmod g+r)")
		}
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, errors.New("not a plain file")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if st.Nlink != 1 {
			return nil, nil, errors.New("the file has more than one name (a hard link); copy it instead")
		}
		if owner >= 0 && int(st.Uid) != owner {
			return nil, nil, errors.New("the file is not owned by the folder's owner")
		}
	}
	if fi.Size() == 0 {
		return nil, nil, errors.New("the file is empty")
	}
	if fi.Size() > max {
		return nil, nil, fmt.Errorf("the file is %s; the limit is %s", humanBytes(fi.Size()), humanBytes(max))
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) != fi.Size() {
		return nil, nil, errors.New("the file changed while it was read; try again")
	}
	return data, fi, nil
}

func folderOwner(dir string) (int, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return -1, err
	}
	if !fi.IsDir() {
		return -1, errors.New("the send-out folder is not a folder")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), nil
	}
	return -1, nil
}

// validName accepts a plain file name in the folder: no path, no hidden file.
func validName(name string) bool {
	return name != "" && name == filepath.Base(name) && !strings.HasPrefix(name, ".") &&
		!strings.ContainsAny(name, "/\\\x00") && len(name) <= 255
}

// ListOutbox lists the send-out folder, newest first.
func ListOutbox(dir string) ([]OutboxFile, error) {
	if dir == "" {
		return nil, errors.New("this bridge has no send-out folder")
	}
	owner, err := folderOwner(dir)
	if err != nil {
		return nil, fmt.Errorf("the send-out folder is not set up: %v", err)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read the send-out folder: %v", err)
	}
	var out []OutboxFile
	for _, e := range ents {
		if !validName(e.Name()) || e.IsDir() {
			continue
		}
		f := OutboxFile{Name: e.Name()}
		if fi, err := e.Info(); err == nil {
			f.Size, f.Modified = fi.Size(), fi.ModTime().Unix()
		}
		a, err := loadOutbox(dir, e.Name(), owner, "auto", false)
		if err != nil {
			f.Problem = err.Error()
		} else {
			f.Fingerprint, f.SendsAs = a.SHA256[:FingerprintLen], a.Kind
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Modified != out[j].Modified {
			return out[i].Modified > out[j].Modified
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > maxListed {
		out = out[:maxListed]
	}
	return out, nil
}

func loadOutbox(dir, name string, owner int, sendAs string, voice bool) (*Attachment, error) {
	if !validName(name) {
		return nil, errors.New("file must be a plain file name from the send-out folder, with no path")
	}
	data, _, err := readRegular(filepath.Join(dir, name), MaxDocBytes, owner)
	if err != nil {
		return nil, err
	}
	return prepare(data, name, "", "", sendAs, voice)
}

// LoadOutboxFile loads a file the owner put in the send-out folder and checks it
// is the one they was shown.
func LoadOutboxFile(dir, name, fingerprint, sendAs string, voice bool) (*Attachment, error) {
	if dir == "" {
		return nil, errors.New("this bridge has no send-out folder")
	}
	fp := strings.ToLower(strings.TrimSpace(fingerprint))
	if len(fp) < FingerprintLen {
		return nil, fmt.Errorf("file_fingerprint is required: the first %d characters shown by whatsapp_list_outbox_files", FingerprintLen)
	}
	owner, err := folderOwner(dir)
	if err != nil {
		return nil, fmt.Errorf("the send-out folder is not set up: %v", err)
	}
	a, err := loadOutbox(dir, name, owner, sendAs, voice)
	if err != nil {
		return nil, fmt.Errorf("the file: %v", err)
	}
	if !strings.HasPrefix(a.SHA256, fp) {
		return nil, errors.New("the file in the send-out folder has changed since it was listed; list it again and show the owner the new details")
	}
	return a, nil
}

// LoadForward loads an attachment the bridge saved. dataDir bounds where it
// may come from: the bridge's media and import folders only.
func LoadForward(dataDir, path, kind, mimeType, fileName, sendAs string) (*Attachment, error) {
	if dataDir == "" || path == "" {
		return nil, errors.New("that attachment is not saved on the bridge")
	}
	clean := filepath.Clean(path)
	okDir := false
	for _, d := range []string{"media", "import"} {
		root := filepath.Join(dataDir, d) + string(filepath.Separator)
		if strings.HasPrefix(clean, root) {
			okDir = true
		}
	}
	if !okDir {
		return nil, errors.New("that attachment is not in the bridge's media folders")
	}
	data, _, err := readRegular(clean, MaxDocBytes, -1)
	if err != nil {
		return nil, fmt.Errorf("the saved attachment: %v", err)
	}
	if fileName == "" {
		fileName = filepath.Base(clean)
	}
	return prepare(data, fileName, kind, mimeType, sendAs, kind == "voice")
}

// prepare decides how a file goes out and fills in what WhatsApp shows.
// logKind and logMime come from the log when forwarding.
func prepare(data []byte, name, logKind, logMime, sendAs string, voice bool) (*Attachment, error) {
	sum := sha256.Sum256(data)
	a := &Attachment{Data: data, SHA256: hex.EncodeToString(sum[:]), FileName: name}
	ext := strings.ToLower(filepath.Ext(name))
	sniff := http.DetectContentType(data)
	a.Mime = logMime
	if a.Mime == "" {
		a.Mime = mime.TypeByExtension(ext)
	}
	if a.Mime == "" || a.Mime == "application/octet-stream" {
		a.Mime = sniff
	}
	if i := strings.IndexByte(a.Mime, ';'); i > 0 && !strings.HasPrefix(a.Mime, "audio/ogg") {
		a.Mime = strings.TrimSpace(a.Mime[:i])
	}
	switch sendAs {
	case "", "auto", "document":
	default:
		return nil, errors.New("send_as must be auto or document")
	}
	a.Kind = "document"
	if sendAs != "document" {
		switch {
		case logKind == "sticker":
			return nil, errors.New("stickers cannot be sent from here")
		case (sniff == "image/jpeg" || sniff == "image/png") && logKind != "document":
			a.Kind, a.Mime = "image", sniff
		case sniff == "video/mp4" || ((logKind == "video" || logKind == "gif" || logKind == "video-note") && strings.HasPrefix(a.Mime, "video/mp4")):
			a.Kind, a.Mime = "video", "video/mp4"
			if logKind == "gif" {
				a.Kind = "gif"
			}
		case isOggOpus(data) && (voice || logKind == "voice"):
			a.Kind, a.Mime = "voice", "audio/ogg; codecs=opus"
			a.Seconds = oggSeconds(data)
		case isAudio(sniff, ext, logKind):
			a.Kind = "audio"
			if a.Mime == "" || !strings.HasPrefix(a.Mime, "audio/") {
				a.Mime = audioMime(ext, sniff)
			}
			if isOggOpus(data) {
				a.Mime = "audio/ogg; codecs=opus"
				a.Seconds = oggSeconds(data)
			}
		}
	}
	if voice && a.Kind != "voice" {
		return nil, errors.New("only an Ogg Opus recording can go as a voice note; send it as audio instead")
	}
	if a.Mime == "" {
		a.Mime = "application/octet-stream"
	}
	switch a.Kind {
	case "image":
		if len(data) > MaxImageBytes {
			return nil, fmt.Errorf("the photo is %s; photos can be up to %s (send_as document sends it uncompressed, up to %s)",
				humanBytes(int64(len(data))), humanBytes(MaxImageBytes), humanBytes(MaxDocBytes))
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, errors.New("the photo cannot be read; send it as a document instead")
		}
		a.Width, a.Height = uint32(cfg.Width), uint32(cfg.Height)
		a.Thumb = thumbnail(data, cfg)
	case "video", "gif", "audio", "voice":
		if len(data) > MaxMediaBytes {
			return nil, fmt.Errorf("it is %s; videos and audio can be up to %s (send_as document allows up to %s)",
				humanBytes(int64(len(data))), humanBytes(MaxMediaBytes), humanBytes(MaxDocBytes))
		}
	}
	return a, nil
}

func isAudio(sniff, ext, logKind string) bool {
	if logKind == "audio" || logKind == "voice" {
		return true
	}
	switch ext {
	case ".mp3", ".m4a", ".aac", ".ogg", ".opus", ".wav", ".amr":
		return true
	}
	return strings.HasPrefix(sniff, "audio/")
}

func audioMime(ext, sniff string) string {
	switch ext {
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".ogg", ".opus":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".amr":
		return "audio/amr"
	}
	if strings.HasPrefix(sniff, "audio/") {
		return sniff
	}
	return "audio/mpeg"
}

// isOggOpus checks for an Ogg stream whose first packet is an Opus header.
func isOggOpus(b []byte) bool {
	if len(b) < 47 || !bytes.HasPrefix(b, []byte("OggS")) {
		return false
	}
	segs := int(b[26])
	start := 27 + segs
	return len(b) >= start+8 && bytes.Equal(b[start:start+8], []byte("OpusHead"))
}

// oggSeconds reads the length of an Ogg Opus recording from its last page.
func oggSeconds(b []byte) uint32 {
	i := bytes.LastIndex(b, []byte("OggS"))
	if i < 0 || len(b) < i+14 {
		return 0
	}
	g := binary.LittleEndian.Uint64(b[i+6 : i+14])
	if g == ^uint64(0) {
		return 0
	}
	return uint32((g + 47999) / 48000)
}

// thumbnail makes the small preview WhatsApp shows before a photo downloads.
func thumbnail(data []byte, cfg image.Config) []byte {
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > 50_000_000 {
		return nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	const side = 72
	w, h := side, side*cfg.Height/cfg.Width
	if cfg.Height > cfg.Width {
		w, h = side*cfg.Width/cfg.Height, side
	}
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	b := src.Bounds()
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// average a small block for a smoother result than nearest neighbour
			x0, x1 := b.Min.X+x*b.Dx()/w, b.Min.X+(x+1)*b.Dx()/w
			y0, y1 := b.Min.Y+y*b.Dy()/h, b.Min.Y+(y+1)*b.Dy()/h
			stepX, stepY := max(1, (x1-x0)/4), max(1, (y1-y0)/4)
			var r, g, bl, n uint64
			for yy := y0; yy < max(y1, y0+1); yy += stepY {
				for xx := x0; xx < max(x1, x0+1); xx += stepX {
					cr, cg, cb, _ := src.At(xx, yy).RGBA()
					r, g, bl, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), n+1
				}
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = uint8(r/n>>8), uint8(g/n>>8), uint8(bl/n>>8), 255
		}
	}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 70}) != nil {
		return nil
	}
	return buf.Bytes()
}

// SaveSentCopy keeps a copy of a sent file with the bridge's media, so the
// read connector can show it like any other attachment. It returns the path.
func SaveSentCopy(mediaDir, account, msgID string, a *Attachment, at time.Time) (string, error) {
	if mediaDir == "" {
		return "", nil
	}
	dir := filepath.Join(mediaDir, account, "sent", at.Format("2006-01"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	ext := strings.ToLower(filepath.Ext(a.FileName))
	if len(ext) > 8 || strings.ContainsAny(ext, "/\\ ") {
		ext = ""
	}
	p := filepath.Join(dir, msgID+ext)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, a.Data, 0o600); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
