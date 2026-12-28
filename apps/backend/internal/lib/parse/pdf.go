package parse

import (
	"bytes"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/ledongthuc/pdf"
)

const maxPages = 2000

type pdfLine struct {
	page       int
	x, y, size float64
	text       string
}

// parsePDF reads the text layer. A PDF has no headings, so they are inferred from font size.
func parsePDF(data []byte, doc *Document) error {
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		if strings.Contains(err.Error(), "encrypt") || strings.Contains(err.Error(), "password") {
			return fail("encrypted", "the PDF is protected by a password")
		}
		return err
	}
	if r.NumPage() > maxPages {
		return fail("too_large", "the PDF has more than %d pages", maxPages)
	}
	var pages [][]pdfLine
	for i := 1; i <= r.NumPage(); i++ {
		pages = append(pages, pageLines(r.Page(i).Content().Text, i))
	}
	dropRepeated(pages)
	buildBlocks(slices.Concat(pages...), doc)
	return nil
}

// pageLines groups glyphs by baseline, orders them left to right and restores missing spaces.
func pageLines(glyphs []pdf.Text, page int) []pdfLine {
	glyphs = slices.DeleteFunc(glyphs, func(g pdf.Text) bool { return g.S == "" || g.S == "\n" || g.FontSize <= 0.5 })
	slices.SortStableFunc(glyphs, func(a, b pdf.Text) int {
		if d := b.Y - a.Y; math.Abs(d) > 0.3*max(a.FontSize, b.FontSize) {
			return int(math.Copysign(1, d))
		}
		return 0
	})
	var lines []pdfLine
	for start := 0; start < len(glyphs); {
		end := start + 1
		for end < len(glyphs) && math.Abs(glyphs[end].Y-glyphs[start].Y) <= 0.3*glyphs[start].FontSize {
			end++
		}
		row := glyphs[start:end]
		start = end
		slices.SortStableFunc(row, func(a, b pdf.Text) int {
			switch {
			case a.X < b.X:
				return -1
			case a.X > b.X:
				return 1
			}
			return 0
		})
		var b strings.Builder
		size, right := 0.0, row[0].X
		for _, g := range row {
			if g.X-right > 0.2*g.FontSize {
				b.WriteByte(' ')
			}
			b.WriteString(g.S)
			w := g.W
			if w <= 0 { // The font gives no widths.
				w = 0.5 * g.FontSize
			}
			right = g.X + w
			size = max(size, g.FontSize)
		}
		if text := cleanLine(b.String()); text != "" {
			lines = append(lines, pdfLine{page: page, x: row[0].X, y: row[0].Y, size: size, text: text})
		}
	}
	return lines
}

var digits = regexp.MustCompile(`\d+`)

// dropRepeated removes headers and footers: the same first or last line, ignoring numbers, on
// most pages.
func dropRepeated(pages [][]pdfLine) {
	if len(pages) < 3 {
		return
	}
	count := map[string]int{}
	edge := func(p []pdfLine, i int) string { return digits.ReplaceAllString(p[i].text, "#") }
	for _, p := range pages {
		if len(p) > 2 {
			count["top"+edge(p, 0)]++
			count["end"+edge(p, len(p)-1)]++
		}
	}
	limit := max(3, len(pages)*6/10)
	for i, p := range pages {
		if len(p) <= 2 {
			continue
		}
		top, end := count["top"+edge(p, 0)] >= limit, count["end"+edge(p, len(p)-1)] >= limit
		if end {
			p = p[:len(p)-1]
		}
		if top {
			p = p[1:]
		}
		pages[i] = p
	}
}

// buildBlocks takes the size that covers the most characters as body text. Larger sizes are headings.
func buildBlocks(lines []pdfLine, doc *Document) {
	weight := map[float64]int{}
	round := func(s float64) float64 { return math.Round(s*2) / 2 }
	for _, l := range lines {
		weight[round(l.size)] += len(l.text)
	}
	body, most := 0.0, 0
	for size, n := range weight {
		if n > most || n == most && size < body {
			body, most = size, n
		}
	}
	var sizes []float64
	for size := range weight {
		if size > body*1.1 {
			sizes = append(sizes, size)
		}
	}
	slices.Sort(sizes)
	slices.Reverse(sizes)

	for i, l := range lines {
		level := slices.Index(sizes, round(l.size)) + 1
		if level > 0 && len(l.text) <= 200 {
			last := len(doc.Blocks) - 1
			// A long heading wraps onto a second line of the same size.
			if last >= 0 && i > 0 && doc.Blocks[last].Kind == Heading && doc.Blocks[last].Level == min(level, 6) && lines[i-1].page == l.page && lines[i-1].y-l.y < 1.6*l.size {
				doc.Blocks[last].Text += " " + l.text
				continue
			}
			doc.Blocks = append(doc.Blocks, Block{Kind: Heading, Level: min(level, 6), Text: l.text, Page: l.page})
			continue
		}
		last := len(doc.Blocks) - 1
		if last >= 0 && i > 0 && doc.Blocks[last].Kind == Paragraph && continues(lines[i-1], l) {
			doc.Blocks[last].Text += " " + l.text
			continue
		}
		doc.Blocks = append(doc.Blocks, Block{Kind: Paragraph, Text: l.text, Page: l.page})
	}
}

func continues(prev, next pdfLine) bool {
	if strings.HasPrefix(next.text, "- ") || strings.HasPrefix(next.text, "• ") {
		return false
	}
	if prev.page != next.page {
		return !strings.ContainsAny(prev.text[len(prev.text)-1:], ".:!?")
	}
	return prev.y-next.y < 1.6*next.size
}
