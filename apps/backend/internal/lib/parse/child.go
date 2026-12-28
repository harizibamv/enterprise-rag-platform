package parse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"
)

const (
	childMemory   = 96 << 20 // four parsers must fit in the worker container
	childOutput   = 64 << 20
	exitRefused   = 10 // stdout holds an Error
	exitMemory    = 11
	watchInterval = 5 * time.Millisecond
)

// Parser is implemented in process for tests and by a child process in production.
type Parser func(ctx context.Context, filename string, data []byte) (*Document, error)

func Inline(_ context.Context, filename string, data []byte) (*Document, error) {
	return Parse(filename, data)
}

// Child returns a parser that runs "<self> parse <filename>". Go cannot stop a stuck goroutine or
// cap its memory, but it can kill a process. The child gets no environment, so no secrets.
func Child(self string, timeout time.Duration) Parser {
	return func(ctx context.Context, filename string, data []byte) (*Document, error) {
		limited, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(limited, self, "parse", filename) // #nosec G204 -- self is this binary, and the name is an argument, not a shell string
		cmd.Env = []string{"SYSTEMROOT=" + os.Getenv("SYSTEMROOT")}
		cmd.Stdin = bytes.NewReader(data)
		cmd.WaitDelay = time.Second
		out := &cappedBuffer{limit: childOutput}
		cmd.Stdout = out
		err := cmd.Run()
		if ctx.Err() != nil {
			return nil, ctx.Err() // The worker is stopping. That is not the document's fault.
		}
		if limited.Err() != nil {
			return nil, fail("parse_timeout", "parsing took longer than %s", timeout)
		}
		if out.full {
			return nil, fail("too_large", "the parsed text is too large")
		}
		var exit *exec.ExitError
		switch {
		case err == nil:
			doc := &Document{}
			return doc, json.Unmarshal(out.Bytes(), doc)
		case !errors.As(err, &exit):
			return nil, fmt.Errorf("start parser: %w", err)
		case exit.ExitCode() == exitRefused:
			refused := &Error{}
			if err := json.Unmarshal(out.Bytes(), refused); err != nil {
				return nil, err
			}
			return nil, refused
		case exit.ExitCode() == exitMemory:
			return nil, fail("too_large", "parsing needs too much memory")
		}
		return nil, fail("parse_crashed", "the parser stopped unexpectedly")
	}
}

type cappedBuffer struct {
	bytes.Buffer
	limit int
	full  bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.Len()+len(p) > c.limit {
		c.full = true
		return 0, io.ErrShortWrite
	}
	return c.Buffer.Write(p)
}

// ChildMain is the "parse" mode. It returns the process exit code.
func ChildMain(filename string, in io.Reader, out io.Writer) int {
	go func() {
		var m runtime.MemStats
		for range time.Tick(watchInterval) {
			if runtime.ReadMemStats(&m); m.HeapAlloc > childMemory {
				os.Exit(exitMemory)
			}
		}
	}()
	data, err := io.ReadAll(in)
	if err != nil {
		return 1
	}
	doc, err := Parse(filename, data)
	var refused *Error
	if errors.As(err, &refused) {
		if json.NewEncoder(out).Encode(refused) != nil {
			return 1
		}
		return exitRefused
	}
	if err != nil || json.NewEncoder(out).Encode(doc) != nil {
		return 1
	}
	return 0
}
