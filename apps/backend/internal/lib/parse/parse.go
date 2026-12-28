// Package parse turns untrusted files into plain text blocks with headings and pages.
package parse

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

type Kind string

const (
	Heading   Kind = "heading"
	Paragraph Kind = "paragraph"
	ListItem  Kind = "list"
	Table     Kind = "table"
	Code      Kind = "code"
)

type Block struct {
	Kind  Kind   `json:"kind"`
	Level int    `json:"level,omitempty"`
	Text  string `json:"text"`
	Page  int    `json:"page,omitempty"`
}

type Document struct {
	MIME   string  `json:"mime"`
	Title  string  `json:"title,omitempty"`
	Blocks []Block `json:"blocks"`
}

const (
	maxText   = 10 << 20
	maxBlocks = 100_000

	MIMEMarkdown = "text/markdown"
	MIMEHTML     = "text/html"
	MIMEPDF      = "application/pdf"
	MIMEDOCX     = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
)

// Error is permanent: parsing the same bytes again cannot succeed.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func fail(code, format string, args ...any) error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Detect uses the content first and the extension second. It refuses files whose content
// contradicts their extension.
func Detect(filename string, data []byte) (string, error) {
	ext := strings.ToLower(path.Ext(filename))
	switch {
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return expect(ext, MIMEPDF, ".pdf")
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		if ext != ".docx" {
			return "", fail("unsupported_type", "only .docx files are accepted in this container format")
		}
		return MIMEDOCX, nil
	}
	if ext == ".pdf" || ext == ".docx" {
		return "", fail("type_mismatch", "the content is not a %s file", ext)
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", fail("unsupported_type", "the content is not UTF-8 text")
	}
	switch ext {
	case ".html", ".htm":
		return MIMEHTML, nil
	case ".md", ".markdown", ".txt":
		return MIMEMarkdown, nil
	}
	return "", fail("unsupported_type", "supported types are Markdown, HTML, DOCX and PDF")
}

func expect(ext, mime, want string) (string, error) {
	if ext != want {
		return "", fail("type_mismatch", "the content is a %s file", want)
	}
	return mime, nil
}

// Parse never panics: the PDF library does on malformed input.
func Parse(filename string, data []byte) (doc *Document, err error) {
	defer func() {
		if r := recover(); r != nil {
			doc, err = nil, fail("malformed", "the file could not be read")
		}
	}()
	mime, err := Detect(filename, data)
	if err != nil {
		return nil, err
	}
	doc = &Document{MIME: mime}
	switch mime {
	case MIMEMarkdown:
		err = parseMarkdown(data, doc)
	case MIMEHTML:
		err = parseHTML(data, doc)
	case MIMEDOCX:
		err = parseDOCX(data, doc)
	case MIMEPDF:
		err = parsePDF(data, doc)
	}
	if err != nil {
		var perr *Error
		if errors.As(err, &perr) {
			return nil, err
		}
		return nil, fail("malformed", "%v", err)
	}
	return doc, normalise(doc)
}

func normalise(doc *Document) error {
	doc.Title = Clean(doc.Title, false)
	kept, size := doc.Blocks[:0], 0
	for _, b := range doc.Blocks {
		b.Text = Clean(b.Text, b.Kind == Code || b.Kind == Table)
		if b.Text == "" {
			continue
		}
		size += len(b.Text)
		kept = append(kept, b)
	}
	doc.Blocks = kept
	switch {
	case len(kept) == 0 && doc.MIME == MIMEPDF:
		return fail("no_text_layer", "the PDF has no text; scanned documents are not supported")
	case len(kept) == 0:
		return fail("empty", "the document has no text")
	case size > maxText || len(kept) > maxBlocks:
		return fail("too_large", "the document has too much text")
	}
	return nil
}

// Clean applies Unicode NFC, removes control and invisible formatting characters, and collapses
// spaces. Invisible characters can hide instructions from a human reviewer.
func Clean(s string, keepLines bool) string {
	s = norm.NFC.String(strings.ToValidUTF8(s, ""))
	if !keepLines {
		return cleanLine(s)
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = cleanLine(lines[i])
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

func cleanLine(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}
