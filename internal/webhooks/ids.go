package webhooks

import (
	"crypto/rand"
	"encoding/hex"
)

// NewID returns a random, prefixed identifier such as "evt_3f9a...".
// The prefix makes ids self-describing in logs and API responses.
func NewID(prefix string) string {
	return prefix + "_" + randomHex(12)
}

// NewSecret returns a fresh signing secret for an endpoint.
func NewSecret() string {
	return "whsec_" + randomHex(32)
}

func randomHex(n int) string {
	b := make([]byte, n)
	// crypto/rand.Read never returns an error since Go 1.24.
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
