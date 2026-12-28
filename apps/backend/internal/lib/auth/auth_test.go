package auth

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

const secret = "0123456789abcdef0123456789abcdef"

func TestLocalRoundTripAndRejections(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l, err := NewLocal("test", secret, time.Hour, func() time.Time { return now })
	require.NoError(t, err)
	want := Identity{Organisation: "org", Subject: "asha"}
	token, err := l.Issue(want)
	require.NoError(t, err)
	got, err := l.Verify(t.Context(), token)
	require.NoError(t, err)
	require.Equal(t, want, got)

	now = now.Add(2 * time.Hour)
	_, err = l.Verify(t.Context(), token)
	require.ErrorIs(t, err, ErrInvalidToken, "expired")

	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, localClaims{Organisation: "org"}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	_, err = l.Verify(t.Context(), unsigned)
	require.ErrorIs(t, err, ErrInvalidToken, "alg none")

	other, err := NewLocal("test", "another-secret-of-at-least-32-chars", time.Hour, func() time.Time { return now })
	require.NoError(t, err)
	forged, err := other.Issue(want)
	require.NoError(t, err)
	_, err = l.Verify(t.Context(), forged)
	require.ErrorIs(t, err, ErrInvalidToken, "wrong key")
}

func TestLocalRefusesProduction(t *testing.T) {
	_, err := NewLocal("production", secret, time.Hour, time.Now)
	require.Error(t, err)
}
