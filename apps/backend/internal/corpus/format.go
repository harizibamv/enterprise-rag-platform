package corpus

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"html"
	"strings"
)

// Section is one heading with its content.
type Section struct {
	Heading string
	Level   int
	Paras   []string
	Bullets []string
	Table   [][]string
}

// Render writes a document in the format of the extension.
func Render(title string, sections []Section, ext string) ([]byte, error) {
	switch ext {
	case ".md":
		return markdown(title, sections), nil
	case ".html":
		return htmlPage(title, sections), nil
	case ".docx":
		return docx(title, sections)
	case ".pdf":
		return pdfFile(title, sections), nil
	}
	return nil, fmt.Errorf("unknown format %s", ext)
}

func markdown(title string, sections []Section) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	for _, s := range sections {
		fmt.Fprintf(&b, "%s %s\n\n", strings.Repeat("#", s.Level), s.Heading)
		for _, p := range s.Paras {
			fmt.Fprintf(&b, "%s\n\n", p)
		}
		for _, p := range s.Bullets {
			fmt.Fprintf(&b, "- %s\n", p)
		}
		for i, row := range s.Table {
			fmt.Fprintf(&b, "| %s |\n", strings.Join(row, " | "))
			if i == 0 {
				fmt.Fprintf(&b, "|%s\n", strings.Repeat("---|", len(row)))
			}
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

func htmlPage(title string, sections []Section) []byte {
	var b strings.Builder
	esc := html.EscapeString
	fmt.Fprintf(&b, "<!doctype html><html><head><title>%s</title><style>p{margin:0}</style></head><body><nav>Home / Handbook</nav><main><h1>%s</h1>\n", esc(title), esc(title))
	for _, s := range sections {
		fmt.Fprintf(&b, "<h%d>%s</h%d>\n", s.Level, esc(s.Heading), s.Level)
		for _, p := range s.Paras {
			fmt.Fprintf(&b, "<p>%s</p>\n", esc(p))
		}
		if len(s.Bullets) > 0 {
			b.WriteString("<ul>")
			for _, p := range s.Bullets {
				fmt.Fprintf(&b, "<li>%s</li>", esc(p))
			}
			b.WriteString("</ul>\n")
		}
		if len(s.Table) > 0 {
			b.WriteString("<table>")
			for i, row := range s.Table {
				cell := "td"
				if i == 0 {
					cell = "th"
				}
				b.WriteString("<tr>")
				for _, c := range row {
					fmt.Fprintf(&b, "<%s>%s</%s>", cell, esc(c), cell)
				}
				b.WriteString("</tr>")
			}
			b.WriteString("</table>\n")
		}
	}
	b.WriteString("</main><footer>Kettleway internal handbook</footer></body></html>")
	return []byte(b.String())
}

func docx(title string, sections []Section) ([]byte, error) {
	var b strings.Builder
	esc := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	para := func(style, text string) {
		props := ""
		if style == "list" {
			props = `<w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="1"/></w:numPr></w:pPr>`
		} else if style != "" {
			props = `<w:pPr><w:pStyle w:val="` + style + `"/></w:pPr>`
		}
		// Word splits sentences into runs at arbitrary places, so do the same.
		cut := len(text) / 2
		fmt.Fprintf(&b, `<w:p>%s<w:r><w:t xml:space="preserve">%s</w:t></w:r><w:r><w:t xml:space="preserve">%s</w:t></w:r></w:p>`, props, esc(text[:cut]), esc(text[cut:]))
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`)
	para("Title", title)
	for _, s := range sections {
		para(fmt.Sprintf("Heading%d", s.Level), s.Heading)
		for _, p := range s.Paras {
			para("", p)
		}
		for _, p := range s.Bullets {
			para("list", p)
		}
		if len(s.Table) > 0 {
			b.WriteString("<w:tbl>")
			for _, row := range s.Table {
				b.WriteString("<w:tr>")
				for _, c := range row {
					b.WriteString("<w:tc>")
					para("", c)
					b.WriteString("</w:tc>")
				}
				b.WriteString("</w:tr>")
			}
			b.WriteString("</w:tbl>")
		}
	}
	b.WriteString(`<w:sectPr/></w:body></w:document>`)

	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, f := range [][2]string{
		{"[Content_Types].xml", `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`},
		{"_rels/.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`},
		{"word/document.xml", b.String()},
	} {
		w, err := zw.Create(f[0])
		if err != nil {
			return nil, err
		}
		if _, err := w.Write([]byte(f[1])); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Helvetica widths for the characters 32 to 126, in thousandths of the font size.
var helvetica = [95]int{
	278, 278, 355, 556, 556, 889, 667, 191, 333, 333, 389, 584, 278, 333, 278, 278, 556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 278, 278, 584, 584, 584, 556,
	1015, 667, 667, 722, 722, 667, 611, 778, 722, 278, 500, 667, 556, 833, 722, 778, 667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 278, 278, 278, 469, 556,
	333, 556, 556, 500, 556, 556, 278, 556, 556, 222, 222, 500, 222, 833, 556, 556, 556, 556, 333, 500, 278, 556, 500, 722, 500, 500, 500, 334, 260, 334, 584,
}

func textWidth(s string, size float64) (w float64) {
	for _, r := range s {
		if r >= 32 && r <= 126 {
			w += float64(helvetica[r-32])
		}
	}
	return w * size / 1000
}

func wrap(s string, size, width float64) (lines []string) {
	line := ""
	for _, w := range strings.Fields(s) {
		if line != "" && textWidth(line+" "+w, size) > width {
			lines = append(lines, line)
			line = w
			continue
		}
		line = strings.TrimSpace(line + " " + w)
	}
	return append(lines, line)
}

// pdfFile writes A4 pages with a repeated header and footer, as office software does.
func pdfFile(title string, sections []Section) []byte {
	const left, top, bottom, width = 60.0, 770.0, 70.0, 475.0
	var pages []string
	var page strings.Builder
	y := top
	put := func(x, y, size float64, s string) {
		s = strings.NewReplacer(`\`, `\\`, "(", `\(`, ")", `\)`).Replace(s)
		fmt.Fprintf(&page, "BT /F1 %.1f Tf 1 0 0 1 %.2f %.2f Tm (%s) Tj ET\n", size, x, y, s)
	}
	finish := func() {
		put(left, 810, 8, "Kettleway - "+title)
		put(left, 40, 8, fmt.Sprintf("Page %d", len(pages)+1))
		pages = append(pages, page.String())
		page.Reset()
		y = top
	}
	block := func(size, before float64, s string) {
		y -= before
		for _, l := range wrap(s, size, width) {
			if y < bottom {
				finish()
			}
			put(left, y, size, l)
			y -= size * 1.3
		}
	}
	block(20, 0, title)
	for _, s := range sections {
		block([]float64{20, 20, 15, 13}[min(s.Level, 3)], 14, s.Heading)
		for _, p := range s.Paras {
			block(10, 8, p)
		}
		for _, p := range s.Bullets {
			block(10, 6, "- "+p)
		}
		for _, row := range s.Table {
			block(10, 8, strings.Join(row, " | "))
		}
	}
	finish()

	var out bytes.Buffer
	var offsets []int
	object := func(body string) {
		offsets = append(offsets, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}
	out.WriteString("%PDF-1.4\n")
	object("<< /Type /Catalog /Pages 2 0 R >>")
	kids := make([]string, len(pages))
	for i := range pages {
		kids[i] = fmt.Sprintf("%d 0 R", 4+2*i)
	}
	object(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)))
	object(fmt.Sprintf("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding /FirstChar 32 /LastChar 126 /Widths %v >>", helvetica))
	for i, p := range pages {
		object(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", 5+2*i))
		object(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(p), p))
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, o := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	return out.Bytes()
}
