// Package chunk splits parsed documents into passages. Every passage is an exact slice of the
// canonical text, so its offsets can be checked.
package chunk

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"enterprise-rag-platform/backend/internal/lib/parse"
)

const (
	// Structure follows headings and paragraphs. Fixed is a sliding window, kept for comparison.
	Structure = "structure-v1"
	Fixed     = "fixed-v1"

	target  = 260 // estimated tokens
	limit   = 340 // the embedding model accepts 512 real tokens
	overlap = 40
)

type Chunk struct {
	Text    string
	Heading string // path such as "Refunds > Late orders"
	Start   int    // byte offsets into Canonical
	End     int
	Page    int
	PageEnd int
	Tokens  int
}

// Canonical is the document's text as one string: blocks separated by a blank line.
func Canonical(doc *parse.Document) string {
	parts := make([]string, len(doc.Blocks))
	for i, b := range doc.Blocks {
		parts[i] = b.Text
	}
	return strings.Join(parts, "\n\n")
}

// ID is deterministic, so processing a version twice writes the same rows.
func ID(document string, version, index int, strategy string) string {
	return fmt.Sprintf("%s#v%d#c%04d#%s", document, version, index, strategy)
}

// Tokens estimates WordPiece tokens without the model's vocabulary, and errs on the high side
// for ordinary prose.
func Tokens(s string) (n int) {
	run := 0
	flush := func() { n += (run + 4) / 5; run = 0 }
	for _, r := range s {
		switch {
		case unicode.IsLetter(r):
			run++
			if r > unicode.MaxLatin1 { // Other scripts split into small pieces.
				run += 4
			}
		case unicode.IsDigit(r):
			run += 2
		default:
			flush()
			if !unicode.IsSpace(r) {
				n++
			}
		}
	}
	flush()
	return n
}

func Split(doc *parse.Document, strategy string) ([]Chunk, error) {
	switch strategy {
	case Structure:
		return structure(doc), nil
	case Fixed:
		return fixed(doc), nil
	}
	return nil, fmt.Errorf("unknown chunking strategy %q", strategy)
}

// piece is an unbreakable span: a sentence, a table row or a code line.
type piece struct {
	start, end, page, tokens int
	heading                  string
	head                     bool // part of a heading
	blockStart               bool
}

func pieces(doc *parse.Document) (text string, out []piece) {
	text = Canonical(doc)
	var path [6]string
	at := 0
	for _, b := range doc.Blocks {
		head := b.Kind == parse.Heading
		if head {
			level := min(max(b.Level, 1), 6)
			path[level-1] = b.Text
			for i := level; i < 6; i++ {
				path[i] = ""
			}
		}
		var names []string
		for _, h := range path {
			if h != "" {
				names = append(names, h)
			}
		}
		heading := strings.Join(names, " > ")
		first := true
		for _, span := range sentences(b.Text, b.Kind == parse.Table || b.Kind == parse.Code) {
			for _, s := range hardSplit(b.Text, span) {
				out = append(out, piece{
					start: at + s[0], end: at + s[1], page: b.Page, heading: heading, head: head, blockStart: first,
					tokens: Tokens(b.Text[s[0]:s[1]]),
				})
				first = false
			}
		}
		at += len(b.Text) + 2
	}
	return text, out
}

// sentences returns spans that cover the text except for the spaces between them.
func sentences(s string, byLine bool) (spans [][2]int) {
	start := 0
	add := func(end int) {
		if strings.TrimSpace(s[start:end]) != "" {
			spans = append(spans, [2]int{start, end})
		}
	}
	for i, r := range s {
		cut := byLine && r == '\n'
		if !byLine && r == ' ' && i > 0 && strings.ContainsRune(".!?।", lastRune(s[:i])) {
			next, _ := utf8.DecodeRuneInString(s[i+1:])
			cut = unicode.IsUpper(next) || unicode.IsDigit(next) || !unicode.IsLetter(next)
		}
		if cut {
			add(i)
			start = i + 1
		}
	}
	add(len(s))
	return spans
}

func lastRune(s string) rune { r, _ := utf8.DecodeLastRuneInString(s); return r }

// hardSplit cuts a span that exceeds the limit by itself, between words when it can.
func hardSplit(s string, span [2]int) (out [][2]int) {
	start, end := span[0], span[1]
	for Tokens(s[start:end]) > limit {
		cut, space := start, -1
		for i, r := range s[start:end] {
			if i > 0 && Tokens(s[start:start+i]) >= target {
				cut = start + i
				break
			}
			if r == ' ' {
				space = start + i
			}
		}
		next := cut
		if space > start {
			cut, next = space, space+1
		}
		if cut == start {
			break
		}
		out = append(out, [2]int{start, cut})
		start = next
	}
	return append(out, [2]int{start, end})
}

func build(text string, group []piece) Chunk {
	first, last := group[0], group[len(group)-1]
	c := Chunk{Start: first.start, End: last.end, Heading: first.heading, Page: first.page, PageEnd: last.page}
	// A chunk that begins with headings belongs to the deepest one.
	for _, p := range group {
		c.Heading = p.heading
		if !p.head {
			break
		}
	}
	c.Text = text[c.Start:c.End]
	c.Tokens = Tokens(c.Text)
	return c
}

// structure starts a chunk at every heading and packs whole sentences up to the target size.
func structure(doc *parse.Document) (out []Chunk) {
	text, all := pieces(doc)
	var group []piece
	size, hasBody := 0, false
	flush := func() {
		if len(group) > 0 {
			out = append(out, build(text, group))
		}
		group, size, hasBody = nil, 0, false
	}
	for _, p := range all {
		switch {
		case p.head && hasBody:
			flush()
		case size+p.tokens > limit, size >= target && p.blockStart:
			flush()
		}
		group = append(group, p)
		size += p.tokens
		hasBody = hasBody || !p.head
	}
	flush()
	return out
}

// fixed packs sentences up to the target and repeats the last few, without regard to headings.
func fixed(doc *parse.Document) (out []Chunk) {
	text, all := pieces(doc)
	for start := 0; start < len(all); {
		end, size := start, 0
		for end < len(all) && (end == start || size+all[end].tokens <= target) {
			size += all[end].tokens
			end++
		}
		out = append(out, build(text, all[start:end]))
		if end == len(all) {
			break
		}
		next, back := end, 0
		for next-1 > start && back+all[next-1].tokens <= overlap {
			next--
			back += all[next].tokens
		}
		start = next
	}
	return out
}
