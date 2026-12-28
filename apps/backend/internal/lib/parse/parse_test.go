package parse

import (
	"archive/zip"
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func word(t testing.TB, xml string) []byte {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	f, err := w.Create("word/document.xml")
	require.NoError(t, err)
	_, err = f.Write([]byte(xml))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return b.Bytes()
}

func TestRefusedFilesHaveAPermanentCode(t *testing.T) {
	bomb := `<?xml version="1.0"?><!DOCTYPE d [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;&a;&a;">]><w:document xmlns:w="x"><w:p><w:r><w:t>&b;</w:t></w:r></w:p></w:document>`
	for name, tc := range map[string]struct {
		file string
		data []byte
		code string
	}{
		"program":         {"a.exe", []byte("MZ\x00\x01"), "unsupported_type"},
		"binary as text":  {"a.md", []byte("a\x00b"), "unsupported_type"},
		"pdf as markdown": {"a.md", []byte("%PDF-1.4"), "type_mismatch"},
		"html as pdf":     {"a.pdf", []byte("<html>"), "type_mismatch"},
		"zip as docx": {"a.docx", func() []byte {
			var b bytes.Buffer
			w := zip.NewWriter(&b)
			_, _ = w.Create("x")
			_ = w.Close()
			return b.Bytes()
		}(), "malformed"},
		"spreadsheet":      {"a.xlsx", []byte("PK\x03\x04"), "unsupported_type"},
		"broken pdf":       {"a.pdf", []byte("%PDF-1.4\ngarbage"), "malformed"},
		"entity expansion": {"a.docx", word(t, bomb), "malformed"},
		"empty":            {"a.html", []byte("<p> </p>"), "empty"},
		"zip bomb":         {"a.docx", word(t, `<w:document xmlns:w="x"><w:p>`+strings.Repeat(" ", maxDocumentXML+10)+`</w:p></w:document>`), "too_large"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(tc.file, tc.data)
			require.Equal(t, tc.code, code(err), "%v", err)
		})
	}
}

// Text that a reader cannot see must not become evidence.
func TestR6_HiddenTextIsDropped(t *testing.T) {
	doc, err := Parse("a.html", []byte(`<h1>Policy</h1><p>Visible</p><p style="display: none">SECRET1</p><div hidden>SECRET2</div><script>SECRET3</script><!-- SECRET4 --><p>zero`+"\u200b\u202e"+`width</p>`))
	require.NoError(t, err)
	require.Equal(t, []Block{{Kind: Heading, Level: 1, Text: "Policy"}, {Kind: Paragraph, Text: "Visible"}, {Kind: Paragraph, Text: "zerowidth"}}, doc.Blocks)

	doc, err = Parse("a.docx", word(t, `<w:document xmlns:w="x"><w:p><w:r><w:t>Seen</w:t></w:r><w:r><w:rPr><w:vanish/></w:rPr><w:t>SECRET</w:t></w:r><w:del><w:r><w:t>OLD</w:t></w:r></w:del></w:p></w:document>`))
	require.NoError(t, err)
	require.Equal(t, "Seen", doc.Blocks[0].Text)

	doc, err = Parse("a.md", []byte("# T\n\nText <!-- SECRET --> here\n\n<script>SECRET</script>\n"))
	require.NoError(t, err)
	for _, b := range doc.Blocks {
		require.NotContains(t, b.Text, "SECRET")
	}
}

func FuzzParse(f *testing.F) {
	f.Add("a.pdf", []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<</Root 1 0 R>>\nstartxref\n9\n%%EOF"))
	f.Add("a.docx", word(f, `<w:document xmlns:w="x"><w:tbl><w:tr><w:tc><w:p/></w:tc></w:tr></w:tbl></w:document>`))
	f.Add("a.html", []byte("<table><tr><td><table><p>"))
	f.Add("a.md", []byte("| a |\n|---|\n| b |"))
	f.Fuzz(func(t *testing.T, name string, data []byte) {
		doc, err := Parse(name, data)
		if err == nil && len(doc.Blocks) == 0 {
			t.Fatal("no blocks and no error")
		}
		if err != nil && code(err) == "" {
			t.Fatalf("untyped error %v", err)
		}
	})
}
