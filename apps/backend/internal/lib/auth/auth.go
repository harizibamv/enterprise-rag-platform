// Package auth verifies bearer tokens. The rest of the service sees only a verified Identity.
package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/clerk/clerk-sdk-go/v2"
	"github.com/clerk/clerk-sdk-go/v2/jwks"
	clerkjwt "github.com/clerk/clerk-sdk-go/v2/jwt"
	"github.com/golang-jwt/jwt/v5"

	"enterprise-rag-platform/backend/internal/config"
)

// Identity names an organisation and a person at the identity provider.
type Identity struct {
	Organisation string
	Subject      string
}

var ErrInvalidToken = errors.New("invalid token")

type Verifier interface {
	Verify(ctx context.Context, token string) (Identity, error)
}

func New(cfg *config.Config) (Verifier, error) {
	if cfg.Auth.Provider == "clerk" {
		cc := &clerk.ClientConfig{}
		cc.Key = clerk.String(cfg.Auth.ClerkSecretKey)
		return &Clerk{keys: jwks.NewClient(cc)}, nil
	}
	return NewLocal(cfg.Env, cfg.Auth.LocalSecret, cfg.Auth.LocalTokenTTL, time.Now)
}

const (
	localIssuer   = "rag-local-issuer"
	localAudience = "enterprise-rag-platform"
)

// Local issues and verifies tokens for development and tests.
type Local struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

type localClaims struct {
	Organisation string `json:"org"`
	jwt.RegisteredClaims
}

func NewLocal(env, secret string, ttl time.Duration, now func() time.Time) (*Local, error) {
	if env == "production" {
		return nil, errors.New("the local token issuer must not run in production")
	}
	if len(secret) < 32 {
		return nil, errors.New("the local token secret must have at least 32 characters")
	}
	return &Local{secret: []byte(secret), ttl: ttl, now: now}, nil
}

func (l *Local) Issue(id Identity) (string, error) {
	now := l.now()
	return jwt.NewWithClaims(jwt.SigningMethodHS256, localClaims{
		Organisation: id.Organisation,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: localIssuer, Audience: jwt.ClaimStrings{localAudience}, Subject: id.Subject,
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(l.ttl)),
		},
	}).SignedString(l.secret)
}

func (l *Local) Verify(_ context.Context, token string) (Identity, error) {
	var claims localClaims
	_, err := jwt.ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) { return l.secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(localIssuer), jwt.WithAudience(localAudience),
		jwt.WithExpirationRequired(), jwt.WithTimeFunc(l.now))
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	return complete(Identity{Organisation: claims.Organisation, Subject: claims.Subject})
}

// Clerk verifies session tokens against the instance's published keys.
type Clerk struct{ keys *jwks.Client }

func (c *Clerk) Verify(ctx context.Context, token string) (Identity, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	claims, err := clerkjwt.Verify(ctx, &clerkjwt.VerifyParams{Token: token, JWKSClient: c.keys})
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	return complete(Identity{Organisation: claims.ActiveOrganizationID, Subject: claims.Subject})
}

func complete(id Identity) (Identity, error) {
	if id.Organisation == "" || id.Subject == "" {
		return Identity{}, fmt.Errorf("%w: organisation and subject are required", ErrInvalidToken)
	}
	return id, nil
}
