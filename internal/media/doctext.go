package media

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// MaxTextRunes caps the text kept for one document.
const MaxTextRunes = 500_000

// docType sorts an attachment into what the worker can do with it.
func docType(kind, mimeType, fileName string) string {
	m := strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
	ext := strings.ToLower(filepath.Ext(fileName))
	switch kind {
	case "image":
		return "image"
	case "sticker":
		return "sticker"
	case "voice", "audio":
		return "audio"
	case "video", "video-note", "gif":
		return "video"
	}
	switch {
	case m == "application/pdf" || ext == ".pdf":
		return "pdf"
	case strings.HasPrefix(m, "image/") || ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" || ext == ".heic" || ext == ".gif":
		return "image"
	case strings.HasPrefix(m, "audio/") || ext == ".mp3" || ext == ".m4a" || ext == ".ogg" || ext == ".opus" || ext == ".wav" || ext == ".aac" || ext == ".flac":
		return "audio"
	case strings.HasPrefix(m, "video/") || ext == ".mp4" || ext == ".mov" || ext == ".m4v" || ext == ".3gp" || ext == ".webm" || ext == ".mkv":
		return "video"
	case ext == ".docx" || ext == ".docm" || strings.Contains(m, "wordprocessingml"):
		return "docx"
	case ext == ".xlsx" || ext == ".xlsm" || strings.Contains(m, "spreadsheetml"):
		return "xlsx"
	case ext == ".pptx" || strings.Contains(m, "presentationml"):
		return "pptx"
	case ext == ".odt" || ext == ".ods" || ext == ".odp" || strings.Contains(m, "opendocument"):
		return "odf"
	case strings.HasPrefix(m, "text/") || isTextExt(ext) || m == "application/json" || m == "application/xml":
		return "text"
	}
	return ""
}

func isTextExt(ext string) bool {
	switch ext {
	case ".txt", ".csv", ".tsv", ".md", ".json", ".xml", ".html", ".htm", ".vcf", ".ics", ".log", ".eml", ".yaml", ".yml", ".rtf", ".srt":
		return true
	}
	return false
}

// plainText reads a text file, refusing binary content.
func plainText(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4*MaxTextRunes))
	if err != nil {
		return "", err
	}
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	if bytes.IndexByte(b, 0) >= 0 {
		return "", errors.New("not a text file")
	}
	if !utf8.Valid(b) {
		b = []byte(strings.ToValidUTF8(string(b), "?"))
	}
	return capText(string(b)), nil
}

func capText(s string) string {
	if utf8.RuneCountInString(s) <= MaxTextRunes {
		return s
	}
	r := []rune(s)
	return string(r[:MaxTextRunes])
}

// officeText pulls the readable text out of a Word, Excel, PowerPoint or
// OpenDocument file (all zip archives of XML). It keeps paragraphs, rows
// and slides apart with line breaks; formatting is dropped.
func officeText(path, typ string) (string, int, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", 0, err
	}
	defer zr.Close()
	files := map[string]*zip.File{}
	var names []string
	for _, f := range zr.File {
		files[f.Name] = f
		names = append(names, f.Name)
	}
	sort.Strings(names)
	read := func(name string) []byte {
		f := files[name]
		if f == nil || f.UncompressedSize64 > 64<<20 {
			return nil
		}
		rc, err := f.Open()
		if err != nil {
			return nil
		}
		defer rc.Close()
		b, _ := io.ReadAll(io.LimitReader(rc, 64<<20))
		return b
	}
	var sb strings.Builder
	parts := 0
	switch typ {
	case "docx":
		sb.WriteString(xmlText(read("word/document.xml"), map[string]string{"p": "\n", "tab": "\t", "br": "\n", "tr": "\n", "tc": "\t"}))
		parts = 1
	case "pptx":
		slides := numbered(names, "ppt/slides/slide", ".xml")
		for i, n := range slides {
			if i > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString("[slide " + itoa(i+1) + "]\n")
			sb.WriteString(xmlText(read(n), map[string]string{"p": "\n", "br": "\n"}))
		}
		parts = len(slides)
	case "xlsx":
		shared := sharedStrings(read("xl/sharedStrings.xml"))
		sheets := numbered(names, "xl/worksheets/sheet", ".xml")
		for i, n := range sheets {
			if i > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString("[sheet " + itoa(i+1) + "]\n")
			sb.WriteString(sheetText(read(n), shared))
		}
		parts = len(sheets)
	case "odf":
		sb.WriteString(xmlText(read("content.xml"), map[string]string{"p": "\n", "h": "\n", "tab": "\t", "line-break": "\n", "table-row": "\n", "table-cell": "\t", "page": "\n\n"}))
		parts = 1
	}
	text := strings.TrimSpace(collapseBlank(sb.String()))
	return capText(text), parts, nil
}

// numbered returns prefixN.suffix entries ordered by N.
func numbered(names []string, prefix, suffix string) []string {
	type e struct {
		n    int
		name string
	}
	var es []e
	for _, n := range names {
		if strings.HasPrefix(n, prefix) && strings.HasSuffix(n, suffix) {
			mid := strings.TrimSuffix(strings.TrimPrefix(n, prefix), suffix)
			k := 0
			ok := mid != ""
			for _, c := range mid {
				if c < '0' || c > '9' {
					ok = false
					break
				}
				k = k*10 + int(c-'0')
			}
			if ok {
				es = append(es, e{k, n})
			}
		}
	}
	sort.Slice(es, func(i, j int) bool { return es[i].n < es[j].n })
	out := make([]string, len(es))
	for i, x := range es {
		out[i] = x.name
	}
	return out
}

var emptyElems = map[string]bool{"tab": true, "br": true, "line-break": true}

// xmlText concatenates character data, adding a separator after the
// elements named in breaks (matched on the local name).
func xmlText(b []byte, breaks map[string]string) string {
	if len(b) == 0 {
		return ""
	}
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	var sb strings.Builder
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.CharData:
			sb.Write(t)
		case xml.StartElement:
			// Tabs and line breaks are empty elements: emit them where they
			// start. Paragraphs, rows and cells end with their separator.
			if sep, ok := breaks[t.Name.Local]; ok && emptyElems[t.Name.Local] {
				sb.WriteString(sep)
			}
		case xml.EndElement:
			if sep, ok := breaks[t.Name.Local]; ok && !emptyElems[t.Name.Local] {
				sb.WriteString(sep)
			}
		}
	}
	return sb.String()
}

func sharedStrings(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	var out []string
	var cur strings.Builder
	inSI, inT := false, false
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI = true
				cur.Reset()
			case "t":
				inT = true
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "si":
				inSI = false
				out = append(out, cur.String())
			case "t":
				inT = false
			}
		case xml.CharData:
			if inSI && inT {
				cur.Write(t)
			}
		}
	}
	return out
}

// sheetText writes one worksheet as tab-separated rows.
func sheetText(b []byte, shared []string) string {
	if len(b) == 0 {
		return ""
	}
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	var sb strings.Builder
	var cellType string
	var val strings.Builder
	inV, inT, firstCell := false, false, true
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				firstCell = true
			case "c":
				cellType = ""
				for _, a := range t.Attr {
					if a.Name.Local == "t" {
						cellType = a.Value
					}
				}
				val.Reset()
			case "v":
				inV = true
			case "t":
				inT = true
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inV = false
			case "t":
				inT = false
			case "c":
				v := val.String()
				if cellType == "s" {
					if i, ok := atoi(v); ok && i >= 0 && i < len(shared) {
						v = shared[i]
					}
				}
				if !firstCell {
					sb.WriteByte('\t')
				}
				sb.WriteString(v)
				firstCell = false
			case "row":
				sb.WriteByte('\n')
			}
		case xml.CharData:
			if inV || inT {
				val.Write(t)
			}
		}
	}
	return sb.String()
}

func collapseBlank(s string) string {
	lines := strings.Split(s, "\n")
	out := lines[:0]
	blank := 0
	for _, l := range lines {
		l = strings.TrimRight(l, " \t\r")
		if l == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func atoi(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}
