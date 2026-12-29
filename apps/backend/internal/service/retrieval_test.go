package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/repository"
)

func TestSelectiveKeepsTheRarestWords(t *testing.T) {
	common := map[string]float64{"order": 9000, "refund": 4000, "city": 90_000}
	require.Equal(t, []string{"zanzibar", "refund"}, selective([]string{"city", "order", "refund", "zanzibar"}, common, 10_000))
	require.Equal(t, []string{"city"}, selective([]string{"city"}, common, 10_000), "one word always stays")
	require.Len(t, selective([]string{"city", "order", "refund"}, common, 200_000), 3)
	require.Empty(t, selective(nil, common, 10))
}

func TestFuse(t *testing.T) {
	h := func(ids ...string) (out []repository.Hit) {
		for _, id := range ids {
			out = append(out, repository.Hit{ChunkID: id})
		}
		return out
	}
	got := fuse(h("a", "b", "c"), h("c", "d"), 3)
	require.Len(t, got, 3)
	require.Equal(t, "c", got[0].ChunkID, "found by both")
	require.InDelta(t, 1.0/63+1.0/61, got[0].Fused, 1e-12)
	require.Equal(t, []int{3, 1}, []int{got[0].VectorRank, got[0].KeywordRank})
	require.Equal(t, "a", got[1].ChunkID)
	require.Empty(t, fuse(nil, nil, 5))
}

func TestStandalone(t *testing.T) {
	const before = "What is the refund rule for missing items?"
	for q, joined := range map[string]bool{
		"And how soon must they report it?":                    true,
		"How much can I approve for that?":                     true,
		"What evidence?":                                       true,
		"What is the delivery radius in Pune for restaurants?": false,
	} {
		want := q
		if joined {
			want = before + " " + q
		}
		require.Equal(t, want, Standalone(q, before))
		require.Equal(t, q, Standalone(q, ""))
	}
}

func TestPercentile(t *testing.T) {
	d := []time.Duration{4, 1, 3, 2}
	require.Equal(t, time.Duration(2), Percentile(d, 0.5))
	require.Equal(t, time.Duration(4), Percentile(d, 0.95))
	require.Equal(t, time.Duration(4), d[0])
	require.Zero(t, Percentile(nil, 0.5))
}
