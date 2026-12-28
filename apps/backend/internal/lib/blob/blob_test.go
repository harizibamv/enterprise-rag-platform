package blob

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("disk pulled") }

func TestDisk(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	ctx := t.Context()

	require.NoError(t, d.Put(ctx, "t1/d1/v1", strings.NewReader("hello")))
	r, err := d.Get(ctx, "t1/d1/v1")
	require.NoError(t, err)
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "hello", string(b))

	require.Error(t, d.Put(ctx, "t1/d1/v2", brokenReader{}))
	var keys []string
	require.NoError(t, d.List(ctx, "t1", func(k string) error { keys = append(keys, k); return nil }))
	require.Equal(t, []string{"t1/d1/v1"}, keys, "a failed write leaves nothing behind")

	for _, bad := range []string{"../x", "/etc/passwd", "a/../../b", "", `a\..\b`} {
		require.Error(t, d.Put(ctx, bad, strings.NewReader("x")), bad)
	}
	require.NoError(t, d.Delete(ctx, "t1/d1/v1"))
	require.NoError(t, d.Delete(ctx, "t1/d1/v1"), "deleting twice is fine")
	_, err = d.Get(ctx, "t1/d1/v1")
	require.ErrorIs(t, err, ErrNotFound)
}
