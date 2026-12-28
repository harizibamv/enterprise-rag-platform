package parse

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strconv"
	"strings"
)

const (
	maxZipEntries  = 5000
	maxDocumentXML = 64 << 20
)

// parseDOCX reads only word/document.xml. encoding/xml resolves no external entities and refuses
// undefined ones, so entity expansion attacks do not work.
func parseDOCX(data []byte, doc *Document) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	if len(zr.File) > maxZipEntries {
		return fail("too_large", "the archive has too many entries")
	}
	for _, f := range zr.File {
		if f.Name != "word/document.xml" {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return err
		}
		defer func() { _ = r.Close() }()
		// The declared size can lie, so the limit applies to the bytes that come out.
		limited := &io.LimitedReader{R: r, N: maxDocumentXML}
		err = readWord(xml.NewDecoder(limited), doc)
		if limited.N <= 0 {
			return fail("too_large", "the document expands to too much data")
		}
		return err
	}
	return fail("malformed", "word/document.xml is missing")
}

type wordState struct {
	doc         *Document
	text        strings.Builder
	level       int
	list        bool
	hidden      bool
	inText      bool
	tableDepth  int
	cell        []string
	row         []string
	rows        []string
	elementsCut int // depth inside deleted text or a text box fallback copy
}

func attr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func styleLevel(style string) int {
	style = strings.ToLower(strings.ReplaceAll(style, " ", ""))
	if style == "title" {
		return 1
	}
	if n, ok := strings.CutPrefix(style, "heading"); ok {
		if level, err := strconv.Atoi(n); err == nil && level >= 1 && level <= 9 {
			return min(level, 6)
		}
	}
	return 0
}

func readWord(d *xml.Decoder, doc *Document) error {
	s := &wordState{doc: doc}
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			s.start(t)
		case xml.EndElement:
			s.end(t.Name.Local)
		case xml.CharData:
			if s.inText && !s.hidden && s.elementsCut == 0 {
				s.text.Write(t)
			}
		}
	}
}

func (s *wordState) start(e xml.StartElement) {
	switch e.Name.Local {
	case "del", "Fallback":
		s.elementsCut++
	case "p":
		s.level, s.list = 0, false
	case "pStyle":
		if l := styleLevel(attr(e, "val")); l > 0 {
			s.level = l
		}
	case "outlineLvl":
		if n, err := strconv.Atoi(attr(e, "val")); err == nil && n >= 0 && n < 6 {
			s.level = n + 1
		}
	case "numPr":
		s.list = true
	case "r":
		s.hidden = false
	case "vanish":
		v := attr(e, "val")
		s.hidden = v != "0" && v != "false"
	case "t":
		s.inText = true
	case "tab", "br", "cr":
		if !s.hidden && s.elementsCut == 0 {
			s.text.WriteByte(' ')
		}
	case "tbl":
		s.tableDepth++
	}
}

func (s *wordState) end(name string) {
	switch name {
	case "del", "Fallback":
		s.elementsCut--
	case "t":
		s.inText = false
	case "p":
		text := s.text.String()
		s.text.Reset()
		if s.tableDepth > 0 {
			s.cell = append(s.cell, cleanLine(text))
			return
		}
		b := Block{Kind: Paragraph, Text: text}
		switch {
		case s.level > 0:
			b.Kind, b.Level = Heading, s.level
		case s.list:
			b.Kind = ListItem
		}
		s.doc.Blocks = append(s.doc.Blocks, b)
	case "tc":
		if s.tableDepth == 1 {
			s.row = append(s.row, strings.TrimSpace(strings.Join(s.cell, " ")))
			s.cell = nil
		}
	case "tr":
		if s.tableDepth == 1 {
			s.rows = append(s.rows, strings.Join(s.row, " | "))
			s.row = nil
		}
	case "tbl":
		s.tableDepth--
		if s.tableDepth == 0 {
			s.doc.Blocks = append(s.doc.Blocks, Block{Kind: Table, Text: strings.Join(s.rows, "\n")})
			s.rows = nil
		}
	}
}
