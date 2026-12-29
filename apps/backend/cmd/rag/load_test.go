package main

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHistogramQuantileInterpolates(t *testing.T) {
	h := histogram{count: 100, bounds: []float64{.1, .2, .4, math.Inf(1)}, upTo: []uint64{50, 90, 99, 100}}
	require.InDelta(t, .1, h.quantile(.5), 1e-9)
	require.InDelta(t, .15, h.quantile(.7), 1e-9)
	require.InDelta(t, .4, h.quantile(.99), 1e-9)
	require.InDelta(t, .4, h.quantile(1), 1e-9, "beyond the last bound only that bound is known")
}

func TestLoadTextIsRepeatableAndVaried(t *testing.T) {
	a, sections := loadText(5)
	b, _ := loadText(5)
	other, _ := loadText(6)
	require.Equal(t, a, b)
	require.NotEqual(t, a, other)
	require.Len(t, sections, loadSections)
	words := map[string]bool{}
	for n := range uint64(vocabulary) {
		words[loadWord(n)] = true
	}
	require.Len(t, words, vocabulary, "every number has its own word")
}
