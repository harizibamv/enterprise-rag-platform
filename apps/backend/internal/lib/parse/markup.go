package parse

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// maxDepth bounds recursion on hostile nesting.
const maxDepth = 512

// parseMarkdown renders to HTML and shares the HTML walker. Raw HTML inside Markdown is dropped.
func parseMarkdown(data []byte, doc *Document) error {
	var out bytes.Buffer
	if err := goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough)).Convert(data, &out); err != nil {
		return err
	}
	return parseHTML(out.Bytes(), doc)
}

func parseHTML(data []byte, doc *Document) error {
	root, err := html.Parse(bytes.NewReader(data))
	if err != nil {
		return err
	}
	w := &htmlWalker{doc: doc}
	w.walk(root, 0)
	w.flush()
	return nil
}

type htmlWalker struct {
	doc  *Document
	text strings.Builder
	kind Kind
}

// hidden text is not visible to a reader, so it must not become evidence.
func hidden(n *html.Node) bool {
	switch n.DataAtom {
	case atom.Script, atom.Style, atom.Template, atom.Noscript, atom.Iframe, atom.Object, atom.Svg, atom.Nav, atom.Footer:
		return true
	}
	for _, a := range n.Attr {
		style := strings.ReplaceAll(strings.ToLower(a.Val), " ", "")
		if a.Key == "hidden" || a.Key == "style" && (strings.Contains(style, "display:none") || strings.Contains(style, "visibility:hidden") || strings.Contains(style, "font-size:0")) {
			return true
		}
	}
	return false
}

func headingLevel(a atom.Atom) int {
	switch a {
	case atom.H1:
		return 1
	case atom.H2:
		return 2
	case atom.H3:
		return 3
	case atom.H4:
		return 4
	case atom.H5:
		return 5
	case atom.H6:
		return 6
	}
	return 0
}

func (w *htmlWalker) flush() {
	if w.kind == "" {
		w.kind = Paragraph
	}
	w.doc.Blocks = append(w.doc.Blocks, Block{Kind: w.kind, Text: w.text.String()})
	w.text.Reset()
	w.kind = Paragraph
}

func (w *htmlWalker) walk(n *html.Node, depth int) {
	if depth > maxDepth {
		return
	}
	switch n.Type {
	case html.TextNode:
		w.text.WriteString(n.Data)
		return
	case html.ElementNode:
		if hidden(n) {
			return
		}
	case html.DocumentNode:
	default:
		return
	}
	level := headingLevel(n.DataAtom)
	switch {
	case n.DataAtom == atom.Title:
		w.doc.Title = innerText(n, 0)
		return
	case level > 0:
		w.flush()
		w.doc.Blocks = append(w.doc.Blocks, Block{Kind: Heading, Level: level, Text: innerText(n, 0)})
		return
	case n.DataAtom == atom.Table:
		w.flush()
		w.doc.Blocks = append(w.doc.Blocks, Block{Kind: Table, Text: tableText(n)})
		return
	case n.DataAtom == atom.Pre:
		w.flush()
		w.doc.Blocks = append(w.doc.Blocks, Block{Kind: Code, Text: innerText(n, 0)})
		return
	case n.DataAtom == atom.Br:
		w.text.WriteByte(' ')
		return
	}
	block := isBlock(n.DataAtom)
	if block {
		w.flush()
		if n.DataAtom == atom.Li {
			w.kind = ListItem
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.walk(c, depth+1)
	}
	if block {
		w.flush()
	}
}

func isBlock(a atom.Atom) bool {
	switch a {
	case atom.P, atom.Div, atom.Li, atom.Ul, atom.Ol, atom.Section, atom.Article, atom.Header, atom.Main, atom.Aside,
		atom.Blockquote, atom.Dl, atom.Dt, atom.Dd, atom.Figure, atom.Figcaption, atom.Hr, atom.Address, atom.Form, atom.Details, atom.Summary:
		return true
	}
	return false
}

func innerText(n *html.Node, depth int) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	if depth > maxDepth || n.Type == html.ElementNode && hidden(n) {
		return ""
	}
	if n.DataAtom == atom.Br {
		return "\n"
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(innerText(c, depth+1))
	}
	return b.String()
}

func tableText(table *html.Node) string {
	var rows []string
	var visit func(*html.Node, int)
	visit = func(n *html.Node, depth int) {
		if depth > maxDepth || n.Type == html.ElementNode && hidden(n) {
			return
		}
		if n.DataAtom == atom.Tr {
			var cells []string
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.DataAtom == atom.Td || c.DataAtom == atom.Th {
					cells = append(cells, cleanLine(innerText(c, 0)))
				}
			}
			rows = append(rows, strings.Join(cells, " | "))
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			visit(c, depth+1)
		}
	}
	visit(table, 0)
	return strings.Join(rows, "\n")
}
