package embed

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func cosine(a, b []float32) (s float64) {
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

func TestFakeIsDeterministicAndFindsSharedWords(t *testing.T) {
	f := NewFake("v1")
	v, err := f.Embed(t.Context(), Passage, []string{"refund for missing items", "Refunds: missing item", "driving licence check", ""})
	require.NoError(t, err)
	require.Greater(t, cosine(v[0], v[1]), 0.9)
	require.Less(t, cosine(v[0], v[2]), 0.3)
	for _, x := range v {
		require.InDelta(t, 1, cosine(x, x), 1e-5)
	}
}

func TestR8_RegistryNeverSubstitutesAModel(t *testing.T) {
	r := NewRegistry(NewFake("v1"))
	_, err := r.For(Info{Model: "fake-hash", Version: "v2", Dims: 384})
	require.Error(t, err)
	_, err = r.For(Info{Model: "fake-hash", Version: "v1", Dims: 768})
	require.Error(t, err)
}

func TestTEIClient(t *testing.T) {
	mode := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			_, _ = w.Write([]byte(`{"model_id":"m","model_sha":"other"}`))
			return
		}
		var in struct {
			Inputs   []string `json:"inputs"`
			Truncate *bool    `json:"truncate"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch {
		case mode == "long":
			http.Error(w, `{"error":"`+in.Inputs[0]+`"}`, http.StatusRequestEntityTooLarge)
			return
		case mode == "down":
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case mode == "question":
			if !strings.HasPrefix(in.Inputs[0], "Represent this sentence") {
				w.WriteHeader(http.StatusTeapot)
				return
			}
		case in.Truncate == nil || *in.Truncate || len(in.Inputs) > 2:
			w.WriteHeader(http.StatusTeapot)
			return
		}
		out := make([][]float32, len(in.Inputs))
		for i := range out {
			out[i] = []float32{1, 0}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	c := NewTEI(srv.URL, Info{Model: "m", Version: "v", Dims: 2}, 2, time.Second)
	v, err := c.Embed(t.Context(), Passage, []string{"a", "b", "c"})
	require.NoError(t, err)
	require.Len(t, v, 3)
	mode = "question"
	_, err = c.Embed(t.Context(), Question, []string{"a"})
	require.NoError(t, err)

	mode = "long"
	_, err = c.Embed(t.Context(), Passage, []string{"private text"})
	var perm *PermanentError
	require.ErrorAs(t, err, &perm)
	require.NotContains(t, err.Error(), "private")
	mode = "down"
	_, err = c.Embed(t.Context(), Passage, []string{"x"})
	require.Error(t, err)
	require.NotErrorAs(t, err, &perm)
	require.Error(t, c.Verify(t.Context()), "another model revision")
}
