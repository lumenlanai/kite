// Package officetext extracts bounded, plain UTF-8 text on the user's machine.
// It never follows package links outside the ZIP or executes embedded content.
package officetext

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"io"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/agenttext"
)

const (
	MaxEntries          = 5000
	MaxEntryBytes int64 = 50 << 20
	MaxTotalBytes int64 = 200 << 20
	MaxTextBytes        = 1 << 20
)

var ErrTooLarge = errors.New("office_zip_too_large")
var ErrInvalid = errors.New("office_extract_failed")

type Result struct {
	Text      []byte
	Truncated bool
	BytesRead int64
}
type archive struct {
	files map[string]*zip.File
	read  int64
	out   Result
}

// Extract validates the central directory before opening any entry. Each actual
// decompression is also bounded, including repeated reads of the same entry.
func Extract(r io.ReaderAt, size int64, kind string) (Result, error) {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return Result{}, ErrInvalid
	}
	a := &archive{files: make(map[string]*zip.File)}
	if len(z.File) > MaxEntries {
		return a.out, ErrTooLarge
	}
	var total uint64
	for _, f := range z.File {
		if f.UncompressedSize64 > uint64(MaxEntryBytes) || f.UncompressedSize64 > uint64(MaxTotalBytes)-total {
			return a.out, ErrTooLarge
		}
		total += f.UncompressedSize64
		if path.Clean(strings.TrimSuffix(f.Name, "/")) != strings.TrimSuffix(f.Name, "/") || strings.HasPrefix(f.Name, "/") || strings.Contains(f.Name, "\\") || strings.HasPrefix(f.Name, "../") {
			return a.out, ErrInvalid
		}
		if _, dup := a.files[f.Name]; dup {
			return a.out, ErrInvalid
		}
		a.files[f.Name] = f
	}
	switch kind {
	case "docx":
		err = a.document("word/document.xml", false)
	case "xlsx":
		err = a.workbook()
	case "pptx":
		err = a.presentation()
	default:
		err = ErrInvalid
	}
	a.out.BytesRead = a.read
	if err != nil {
		a.out.Text = nil
		return a.out, err
	}
	return a.out, nil
}

type budgetReader struct {
	r    io.Reader
	a    *archive
	left int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	n := min(b.left, MaxTotalBytes-b.a.read)
	if n <= 0 {
		return 0, ErrTooLarge
	}
	if int64(len(p)) > n {
		p = p[:n]
	}
	got, err := b.r.Read(p)
	b.left -= int64(got)
	b.a.read += int64(got)
	return got, err
}
func (a *archive) tokens(name string, visit func(xml.Token) error) error {
	f := a.files[name]
	if f == nil {
		return ErrInvalid
	}
	r, err := f.Open()
	if err != nil {
		return ErrInvalid
	}
	defer r.Close()
	// LimitReader also caps any ZIP implementation that reports forged lengths.
	d := xml.NewDecoder(io.LimitReader(&budgetReader{r: r, a: a, left: MaxEntryBytes}, MaxEntryBytes+1))
	for {
		token, err := d.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err = visit(token); err != nil {
			return err
		}
	}
}
func (a *archive) write(s string) {
	if a.out.Truncated {
		return
	}
	left := MaxTextBytes - len(a.out.Text)
	if len(s) > left {
		a.out.Truncated = true
		s = s[:left]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	a.out.Text = append(a.out.Text, s...)
}
func attr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}
func (a *archive) document(name string, slide bool) error {
	textDepth, cellDepth := 0, 0
	root := false
	err := a.tokens(name, func(t xml.Token) error {
		switch v := t.(type) {
		case xml.StartElement:
			if v.Name.Local == "document" || slide && (v.Name.Local == "sld" || v.Name.Local == "notes") {
				root = true
			}
			switch v.Name.Local {
			case "t":
				textDepth++
			case "tc":
				cellDepth++
			case "tab":
				a.write("\t")
			case "br":
				a.write("\n")
			}
		case xml.CharData:
			if textDepth > 0 {
				a.write(string(v))
			}
		case xml.EndElement:
			switch v.Name.Local {
			case "t":
				textDepth--
			case "p":
				if cellDepth > 0 {
					a.write(" ")
				} else {
					a.write("\n")
				}
			case "tc":
				cellDepth--
				a.write("\t")
			case "tr":
				a.write("\n")
			}
			if (v.Name.Local == "document" || slide && (v.Name.Local == "sld" || v.Name.Local == "notes")) && !root {
				return ErrInvalid
			}
		}
		return nil
	})
	if err == nil && !root {
		return ErrInvalid
	}
	return err
}

func packageTarget(base, target string) (string, error) {
	target, err := url.PathUnescape(target)
	if err != nil || strings.ContainsAny(target, "\\\x00?#") || strings.Contains(target, ":") {
		return "", ErrInvalid
	}
	if strings.HasPrefix(target, "/") {
		target = strings.TrimPrefix(target, "/")
	} else {
		target = path.Join(path.Dir(base), target)
	}
	target = path.Clean(target)
	if target == "." || target == ".." || strings.HasPrefix(target, "../") {
		return "", ErrInvalid
	}
	return target, nil
}

type relationship struct{ target, kind string }

func (a *archive) relationships(base string) (map[string]relationship, error) {
	name := path.Join(path.Dir(base), "_rels", path.Base(base)+".rels")
	out := make(map[string]relationship)
	if a.files[name] == nil {
		return out, nil
	}
	err := a.tokens(name, func(t xml.Token) error {
		e, ok := t.(xml.StartElement)
		if !ok || e.Name.Local != "Relationship" || strings.EqualFold(attr(e, "TargetMode"), "External") {
			return nil
		}
		target, err := packageTarget(base, attr(e, "Target"))
		if err != nil {
			return err
		}
		id := attr(e, "Id")
		if id == "" {
			return ErrInvalid
		}
		if _, dup := out[id]; dup {
			return ErrInvalid
		}
		out[id] = relationship{target: target, kind: attr(e, "Type")}
		return nil
	})
	return out, err
}
func (a *archive) workbook() error {
	const book = "xl/workbook.xml"
	rels, err := a.relationships(book)
	if err != nil {
		return err
	}
	type sheet struct{ name, id string }
	var sheets []sheet
	err = a.tokens(book, func(t xml.Token) error {
		if e, ok := t.(xml.StartElement); ok && e.Name.Local == "sheet" {
			sheets = append(sheets, sheet{attr(e, "name"), attr(e, "id")})
		}
		return nil
	})
	if err != nil || len(sheets) == 0 {
		return ErrInvalid
	}
	var shared []string
	sharedPath := "xl/sharedStrings.xml"
	for _, r := range rels {
		if strings.HasSuffix(r.kind, "/sharedStrings") {
			sharedPath = r.target
		}
	}
	if a.files[sharedPath] != nil {
		var text strings.Builder
		inText, phonetic := false, false
		err = a.tokens(sharedPath, func(t xml.Token) error {
			switch e := t.(type) {
			case xml.StartElement:
				switch e.Name.Local {
				case "si":
					text.Reset()
				case "t":
					inText = true
				case "rPh":
					phonetic = true
				}
			case xml.CharData:
				if inText && !phonetic {
					text.Write(e)
				}
			case xml.EndElement:
				switch e.Name.Local {
				case "t":
					inText = false
				case "rPh":
					phonetic = false
				case "si":
					shared = append(shared, text.String())
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, s := range sheets {
		rel, ok := rels[s.id]
		if !ok || !strings.HasSuffix(rel.kind, "/worksheet") {
			return ErrInvalid
		}
		a.write(agenttext.T(agenttext.ZH, "file.extract.sheet", agenttext.P{"name": s.name}))
		if err = a.sheet(rel.target, shared); err != nil {
			return err
		}
		a.write("\n")
	}
	return nil
}
func cellColumn(ref string) int {
	n := 0
	for _, c := range ref {
		if c < 'A' || c > 'Z' {
			break
		}
		n = n*26 + int(c-'A'+1)
		if n > 16384 {
			return 0
		}
	}
	return n
}
func (a *archive) sheet(name string, shared []string) error {
	var value strings.Builder
	typ := ""
	capture, inCell := false, false
	col, previous := 0, 0
	return a.tokens(name, func(t xml.Token) error {
		switch e := t.(type) {
		case xml.StartElement:
			switch e.Name.Local {
			case "row":
				previous = 0
			case "c":
				typ = attr(e, "t")
				col = cellColumn(attr(e, "r"))
				value.Reset()
				inCell = true
			case "v", "t":
				if inCell {
					capture = true
				}
			}
		case xml.CharData:
			if capture {
				value.Write(e)
			}
		case xml.EndElement:
			switch e.Name.Local {
			case "v", "t":
				capture = false
			case "c":
				v := value.String()
				if typ == "s" {
					idx, err := strconv.Atoi(v)
					if err != nil || idx < 0 || idx >= len(shared) {
						return ErrInvalid
					}
					v = shared[idx]
				}
				if col <= 0 {
					col = previous + 1
				}
				if previous > 0 {
					a.write("\t")
				}
				for gap := previous + 1; gap < col; gap++ {
					a.write("\t")
				}
				a.write(v)
				previous = col
				inCell = false
			case "row":
				a.write("\n")
			}
		}
		return nil
	})
}
func (a *archive) presentation() error {
	const pres = "ppt/presentation.xml"
	rels, err := a.relationships(pres)
	if err != nil {
		return err
	}
	var ids []string
	err = a.tokens(pres, func(t xml.Token) error {
		if e, ok := t.(xml.StartElement); ok && e.Name.Local == "sldId" {
			for _, attr := range e.Attr {
				if attr.Name.Local == "id" && attr.Name.Space != "" {
					ids = append(ids, attr.Value)
				}
			}
		}
		return nil
	})
	if err != nil || len(ids) == 0 {
		return ErrInvalid
	}
	for i, id := range ids {
		rel, ok := rels[id]
		if !ok || !strings.HasSuffix(rel.kind, "/slide") {
			return ErrInvalid
		}
		a.write(agenttext.T(agenttext.ZH, "file.extract.slide", agenttext.P{"number": i + 1}))
		if err = a.document(rel.target, true); err != nil {
			return err
		}
		notes, err := a.relationships(rel.target)
		if err != nil {
			return err
		}
		for _, note := range notes {
			if strings.HasSuffix(note.kind, "/notesSlide") {
				a.write(agenttext.T(agenttext.ZH, "file.extract.notes", nil))
				if err = a.document(note.target, true); err != nil {
					return err
				}
			}
		}
		a.write("\n")
	}
	return nil
}
