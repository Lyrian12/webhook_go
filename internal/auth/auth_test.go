package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var (
	now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg = Config{
		Secret:   []byte(strings.Repeat("s", MinSecretLength)),
		Issuer:   DefaultIssuer,
		Audience: DefaultAudience,
	}
)

func newVerifier(t *testing.T, at time.Time) *Verifier {
	t.Helper()
	v, err := NewVerifier(cfg, func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func issue(t *testing.T, c Config, ttl time.Duration) string {
	t.Helper()
	tok, err := Issue(c, "ci-bot", ttl, now)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestIssueAndVerifyRoundTrip(t *testing.T) {
	tok := issue(t, cfg, time.Hour)

	claims, err := newVerifier(t, now.Add(time.Minute)).VerifyHeader("Bearer " + tok)
	if err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
	if claims.Subject != "ci-bot" {
		t.Fatalf("want subject ci-bot, got %q", claims.Subject)
	}
}

func TestVerifyRejects(t *testing.T) {
	good := issue(t, cfg, time.Hour)

	otherSecret := cfg
	otherSecret.Secret = []byte(strings.Repeat("x", MinSecretLength))
	otherIssuer := cfg
	otherIssuer.Issuer = "someone-else"
	otherAudience := cfg
	otherAudience.Audience = "another-api"

	// A token with no exp claim, signed with the right key.
	noExp, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Issuer: cfg.Issuer, Subject: "x", Audience: jwt.ClaimStrings{cfg.Audience},
	}).SignedString(cfg.Secret)

	// alg=none must never be accepted.
	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.RegisteredClaims{
		Issuer: cfg.Issuer, Subject: "x", Audience: jwt.ClaimStrings{cfg.Audience},
		ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)

	// HS512 with the right key: still refused, only HS256 is allowed.
	hs512, _ := jwt.NewWithClaims(jwt.SigningMethodHS512, jwt.RegisteredClaims{
		Issuer: cfg.Issuer, Subject: "x", Audience: jwt.ClaimStrings{cfg.Audience},
		ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
	}).SignedString(cfg.Secret)

	tests := []struct {
		name  string
		token string
		at    time.Time
	}{
		{"expired", good, now.Add(2 * time.Hour)},
		{"not yet valid", good, now.Add(-time.Hour)},
		{"wrong secret", issue(t, otherSecret, time.Hour), now},
		{"wrong issuer", issue(t, otherIssuer, time.Hour), now},
		{"wrong audience", issue(t, otherAudience, time.Hour), now},
		{"no exp", noExp, now},
		{"alg none", none, now},
		{"other algorithm", hs512, now},
		{"tampered", good[:len(good)-2] + "xx", now},
		{"garbage", "not.a.jwt", now},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newVerifier(t, tt.at).Verify(tt.token)
			if !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("want ErrInvalidToken, got %v", err)
			}
		})
	}
}

func TestVerifyHeaderRequiresBearer(t *testing.T) {
	v := newVerifier(t, now)
	tok := issue(t, cfg, time.Hour)

	for _, h := range []string{"", "Bearer", "Bearer   ", "Basic " + tok, tok} {
		if _, err := v.VerifyHeader(h); !errors.Is(err, ErrMissingToken) {
			t.Errorf("header %q: want ErrMissingToken, got %v", h, err)
		}
	}
	if _, err := v.VerifyHeader("bearer " + tok); err != nil {
		t.Errorf("scheme should be case-insensitive: %v", err)
	}
}

func TestConfigValidation(t *testing.T) {
	short := cfg
	short.Secret = []byte("too-short")
	if _, err := NewVerifier(short, nil); err == nil {
		t.Fatal("want error for a short secret")
	}
	if _, err := Issue(short, "x", time.Hour, now); err == nil {
		t.Fatal("want error issuing with a short secret")
	}
	if _, err := Issue(cfg, "", time.Hour, now); err == nil {
		t.Fatal("want error for an empty subject")
	}
	if _, err := Issue(cfg, "x", 0, now); err == nil {
		t.Fatal("want error for a zero ttl")
	}
}
