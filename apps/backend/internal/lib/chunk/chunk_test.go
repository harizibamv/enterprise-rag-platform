package chunk

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/lib/parse"
)

func randomDoc(r *rand.Rand) *parse.Document {
	word := func() string { return strings.Repeat(string(rune('a'+r.IntN(26))), 1+r.IntN(12)) }
	doc := &parse.Document{}
	for range 1 + r.IntN(40) {
		b := parse.Block{Kind: []parse.Kind{parse.Paragraph, parse.Heading, parse.Table, parse.ListItem}[r.IntN(4)], Page: 1 + len(doc.Blocks)/5}
		n := 1 + r.IntN(120)
		if b.Kind == parse.Heading {
			b.Level, n = 1+r.IntN(4), 1+r.IntN(8)
		}
		if r.IntN(30) == 0 {
			n = 2000
		}
		var w []string
		for range n {
			s := word()
			if r.IntN(10) == 0 {
				s += "."
			}
			if b.Kind == parse.Table && r.IntN(8) == 0 {
				s += "\n" + word()
			}
			w = append(w, strings.ToUpper(s[:1])+s[1:])
		}
		b.Text = strings.Join(w, " ")
		doc.Blocks = append(doc.Blocks, b)
	}
	return doc
}

func TestChunksAreExactBoundedAndComplete(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 300 {
		doc := randomDoc(r)
		text := Canonical(doc)
		for _, strategy := range []string{Structure, Fixed} {
			chunks, err := Split(doc, strategy)
			require.NoError(t, err)
			again, err := Split(doc, strategy)
			require.NoError(t, err)
			require.Equal(t, chunks, again, "deterministic")
			covered := 0
			for _, c := range chunks {
				require.Equal(t, text[c.Start:c.End], c.Text)
				require.LessOrEqual(t, c.Tokens, limit+5)
				require.LessOrEqual(t, c.Page, c.PageEnd)
				if c.Start > covered {
					require.Empty(t, strings.TrimSpace(text[covered:c.Start]), "text was skipped")
				}
				covered = max(covered, c.End)
			}
			require.Empty(t, strings.TrimSpace(text[covered:]))
		}
	}
}

func TestStructureKeepsHeadingPath(t *testing.T) {
	doc, err := parse.Parse("a.md", []byte("# Refunds\n\nIntro.\n\n## Late\n\nTwenty percent.\n\n### Limits\n\nUp to 250.\n\n## Missing\n\nFull price.\n"))
	require.NoError(t, err)
	chunks, err := Split(doc, Structure)
	require.NoError(t, err)
	var got []string
	for _, c := range chunks {
		got = append(got, c.Heading)
	}
	require.Equal(t, []string{"Refunds", "Refunds > Late", "Refunds > Late > Limits", "Refunds > Missing"}, got)
}
