// Package auth issues and verifies the bearer tokens that protect the
// management API. Tokens are JWTs signed with HS256 (github.com/golang-jwt/jwt/v5).
//
// Verification is strict on purpose: only HS256 is accepted (no algorithm
// confusion, no "none"), and exp, iss and aud are all required, so a token
// minted for another service or without an expiry is rejected.
package auth

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// DefaultIssuer and DefaultAudience are the iss and aud values tokens
	// carry unless the engine is configured otherwise.
	DefaultIssuer   = "webhook-engine"
	DefaultAudience = "webhook-engine-api"

	// MinSecretLength is the shortest HMAC key accepted: 32 bytes, the
	// output size of SHA-256.
	MinSecretLength = 32

	// leeway tolerates small clock differences between issuer and engine.
	leeway = 30 * time.Second
)

var (
	ErrMissingToken = errors.New("missing bearer token")
	ErrInvalidToken = errors.New("invalid or expired token")
)

// Config holds what both issuing and verifying need.
type Config struct {
	Secret   []byte
	Issuer   string
	Audience string
}

func (c Config) validate() error {
	if len(c.Secret) < MinSecretLength {
		return fmt.Errorf("auth secret must be at least %d bytes, got %d", MinSecretLength, len(c.Secret))
	}
	if c.Issuer == "" || c.Audience == "" {
		return errors.New("auth issuer and audience must not be empty")
	}
	return nil
}

// Claims are the token contents. Subject names the caller (a service or a
// person) and appears in the engine logs.
type Claims struct {
	jwt.RegisteredClaims
}

// Verifier checks bearer tokens.
type Verifier struct {
	cfg    Config
	parser *jwt.Parser
}

// NewVerifier returns a Verifier. now is the clock used for exp/nbf/iat
// checks; pass nil for time.Now.
func NewVerifier(cfg Config, now func() time.Time) (*Verifier, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	opts := []jwt.ParserOption{
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithIssuer(cfg.Issuer),
		jwt.WithAudience(cfg.Audience),
		jwt.WithLeeway(leeway),
	}
	if now != nil {
		opts = append(opts, jwt.WithTimeFunc(now))
	}
	return &Verifier{cfg: cfg, parser: jwt.NewParser(opts...)}, nil
}

// Verify parses and validates a compact JWT. Every failure is reported as
// ErrInvalidToken (wrapping the cause) so callers can't leak details.
func (v *Verifier) Verify(token string) (*Claims, error) {
	claims := &Claims{}
	_, err := v.parser.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) {
		return v.cfg.Secret, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	if claims.Subject == "" {
		return nil, fmt.Errorf("%w: missing sub claim", ErrInvalidToken)
	}
	return claims, nil
}

// VerifyHeader extracts the token from an "Authorization: Bearer <token>"
// header value and verifies it.
func (v *Verifier) VerifyHeader(header string) (*Claims, error) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		return nil, ErrMissingToken
	}
	return v.Verify(strings.TrimSpace(token))
}

// Issue signs a token for subject, valid for ttl from now.
func Issue(cfg Config, subject string, ttl time.Duration, now time.Time) (string, error) {
	if err := cfg.validate(); err != nil {
		return "", err
	}
	if subject == "" {
		return "", errors.New("subject must not be empty")
	}
	if ttl <= 0 {
		return "", errors.New("ttl must be positive")
	}
	claims := Claims{RegisteredClaims: jwt.RegisteredClaims{
		Issuer:    cfg.Issuer,
		Subject:   subject,
		Audience:  jwt.ClaimStrings{cfg.Audience},
		IssuedAt:  jwt.NewNumericDate(now),
		NotBefore: jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
	}}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(cfg.Secret)
}
