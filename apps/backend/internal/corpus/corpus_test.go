package corpus

import (
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/lib/chunk"
	"enterprise-rag-platform/backend/internal/lib/parse"
	"enterprise-rag-platform/backend/internal/model"
)

// Parses every document in every format, and checks that no text is lost or invented and that
// each question's evidence is inside at least one chunk of both strategies.
func TestCorpusSurvivesParsingAndChunking(t *testing.T) {
	docs, questions := Generate()
	require.InDelta(t, 150, len(docs), 15)
	require.GreaterOrEqual(t, len(questions), 115)
	t.Logf("%d documents, %d questions", len(docs), len(questions))

	parsed := map[string]map[string]*parse.Document{}
	paths := map[string]bool{}
	for _, d := range docs {
		require.False(t, paths[d.Path], "duplicate path %s", d.Path)
		paths[d.Path] = true
		parsed[d.Path] = map[string]*parse.Document{}
		for _, ext := range []string{".md", ".html", ".docx", ".pdf"} {
			data, err := Render(d.Title, d.Sections, ext)
			require.NoError(t, err)
			doc, err := parse.Parse("x"+ext, data)
			require.NoError(t, err, d.Path+ext)
			text := chunk.Canonical(doc)
			title := doc.Blocks[0]
			if ext == ".pdf" { // The header of a short PDF cannot be told apart from text, so it stays.
				title = doc.Blocks[1]
			}
			require.Equal(t, d.Title, title.Text, d.Path+ext)
			require.Equal(t, parse.Heading, title.Kind)
			for _, s := range d.Sections {
				found := false
				for _, b := range doc.Blocks {
					found = found || b.Kind == parse.Heading && b.Text == s.Heading && b.Level > 1
				}
				require.True(t, found, "%s%s: heading %q", d.Path, ext, s.Heading)
				for _, p := range append(s.Paras, s.Bullets...) {
					require.Contains(t, text, p, d.Path+ext)
				}
				for _, row := range s.Table {
					require.Contains(t, text, strings.Join(row, " | "), d.Path+ext)
				}
			}
			parsed[d.Path][ext] = doc
		}
	}
	for _, q := range questions {
		if q.Path == "" {
			continue
		}
		doc := parsed[q.Path][path.Ext(q.Path)]
		for _, strategy := range []string{chunk.Structure, chunk.Fixed} {
			chunks, err := chunk.Split(doc, strategy)
			require.NoError(t, err)
			hit := false
			for _, c := range chunks {
				hit = hit || strings.Contains(c.Text, q.Passage)
			}
			require.True(t, hit, "%s %s: no chunk holds %q", q.ID, strategy, q.Passage)
		}
		if q.Answer != "" {
			require.Contains(t, q.Passage, q.Answer, q.ID)
		}
		p := Personas[q.Persona]
		u := model.User{Clearance: p.Clearance, Groups: p.Groups}
		require.Equal(t, q.Type != Restricted, acl(docs, q.Path).Allows(u), q.ID)
	}
}

func acl(docs []Doc, p string) model.ACL {
	for _, d := range docs {
		if d.Path == p {
			return d.ACL
		}
	}
	return model.ACL{}
}

func TestRepeatedPDFHeadersAreRemoved(t *testing.T) {
	para := strings.TrimSpace(strings.Repeat("Partners follow the plan in every zone of the city. ", 60))
	data, err := Render("Long guide", []Section{sec("One", para, para, para), sec("Two", para, para, para)}, ".pdf")
	require.NoError(t, err)
	doc, err := parse.Parse("a.pdf", data)
	require.NoError(t, err)
	text := chunk.Canonical(doc)
	require.NotContains(t, text, "Kettleway - Long guide")
	require.NotContains(t, text, "Page 2")
	require.Equal(t, 360, strings.Count(text, "Partners follow the plan in every zone of the city."), "joined across lines and pages")
	require.GreaterOrEqual(t, doc.Blocks[len(doc.Blocks)-1].Page, 3)
}
