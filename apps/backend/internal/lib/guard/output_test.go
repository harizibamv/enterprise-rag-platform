package guard

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRedactorWorksAtEverySplit(t *testing.T) {
	key := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg\nabc=\n-----END PRIVATE KEY-----"
	for in, want := range map[string]string{
		"Pay Rs 5,000 within 24 hours to 4100.":             "Pay Rs 5,000 within 24 hours to 4100.",
		"Card 4111 1111 1111 1111 is saved.":                "Card [removed] is saved.",
		"Card 4111-1111-1111-1112 has a wrong check digit.": "Card 4111-1111-1111-1112 has a wrong check digit.",
		"ID 2341 2341 2346 ok":                              "ID [removed] ok",
		"Use sk-ant-" + strings.Repeat("a1", 12) + " now":   "Use [removed] now",
		"key AKIA" + "IOSFODNN7EXAMPLE.":                    "key [removed].",
		"before " + key + " after":                          "before [removed] after",
		"- one\n- two\n--- end":                             "- one\n- two\n--- end",
		"Unfinished " + key[:40]:                            "Unfinished [removed]",
		"x " + strings.Repeat("a", 600) + " y":              "x " + strings.Repeat("a", 600) + " y",
	} {
		for _, size := range []int{1, 2, 3, 7, len(in)} {
			r := &Redactor{}
			var out strings.Builder
			for i := 0; i < len(in); i += size {
				out.WriteString(r.Write(in[i:min(i+size, len(in))]))
			}
			out.WriteString(r.Close())
			require.Equal(t, want, out.String(), "size %d", size)
			require.Equal(t, strings.Contains(want, Redacted), r.Removed > 0)
		}
	}
}
