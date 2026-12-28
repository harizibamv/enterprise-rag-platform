package parse

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The test binary plays the child process, with two files that misbehave on purpose.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "parse" {
		switch os.Args[2] {
		case "hang.md":
			time.Sleep(time.Hour)
		case "crash.md":
			os.Exit(2)
		case "hog.md":
			go ChildMain("x.md", os.Stdin, os.Stdout)
			var keep [][]byte
			for {
				keep = append(keep, make([]byte, 1<<20))
				if len(keep) > 4096 {
					os.Exit(3)
				}
			}
		case "env.md":
			if len(os.Environ()) > 1 || os.Getenv("RAG_SECRET") != "" {
				os.Exit(4)
			}
		}
		os.Exit(ChildMain(os.Args[2], os.Stdin, os.Stdout))
	}
	os.Exit(m.Run())
}

func TestChildIsLimited(t *testing.T) {
	t.Setenv("RAG_SECRET", "x")
	self, err := os.Executable()
	require.NoError(t, err)
	parse := Child(self, 5*time.Second)
	for _, name := range []string{"ok.md", "env.md"} {
		doc, err := parse(t.Context(), name, []byte("# Title\n\nText"))
		require.NoError(t, err, name)
		require.Len(t, doc.Blocks, 2)
	}
	for name, want := range map[string]string{"crash.md": "parse_crashed", "hog.md": "too_large", "x.exe": "unsupported_type"} {
		_, err = parse(t.Context(), name, []byte("x"))
		require.Equal(t, want, code(err), "%s: %v", name, err)
	}
	_, err = Child(self, 300*time.Millisecond)(t.Context(), "hang.md", nil)
	require.Equal(t, "parse_timeout", code(err))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = parse(ctx, "ok.md", []byte("x"))
	require.ErrorIs(t, err, context.Canceled, "a stopping worker does not blame the document")
}
