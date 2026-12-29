package rerank

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFakePrefersRareWords(t *testing.T) {
	s, err := Fake{}.Rerank(t.Context(), "refund for cold food", []string{"A refund for cold food.", "A refund for spilled food.", "Parking rules."})
	require.NoError(t, err)
	require.Greater(t, s[0], s[1])
	require.Greater(t, s[1], s[2])
	require.Zero(t, s[2])
	require.InDelta(t, 1, s[0], 1e-9)
	s, err = Fake{}.Rerank(t.Context(), "what is it", []string{"x"})
	require.NoError(t, err)
	require.Equal(t, []float64{0}, s)
}

func TestTEIKeepsOrderAcrossBatches(t *testing.T) {
	reply := func(texts []string) any {
		var out []map[string]any
		for i := len(texts) - 1; i >= 0; i-- { // The real server sorts by score.
			out = append(out, map[string]any{"index": i, "score": float64(len(texts[i])) / 100})
		}
		return out
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Texts []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		_ = json.NewEncoder(w).Encode(reply(in.Texts))
	}))
	defer srv.Close()
	texts := make([]string, 40)
	for i := range texts {
		texts[i] = strings.Repeat("x", i+1)
	}
	s, err := NewTEI(srv.URL, time.Second).Rerank(t.Context(), "q", texts)
	require.NoError(t, err)
	for i := range texts {
		require.InDelta(t, float64(i+1)/100, s[i], 1e-9)
	}
	for _, bad := range []any{[]map[string]any{{"index": 5, "score": 1}}, []map[string]any{{"index": 0, "score": 1}}} {
		reply = func([]string) any { return bad }
		_, err = NewTEI(srv.URL, time.Second).Rerank(t.Context(), "q", texts[:2])
		require.Error(t, err)
	}
}
