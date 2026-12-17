package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SignatureHeader is the HTTP header that carries the signature of a delivery.
//
// Its value looks like:
//
//	t=1767225600,v1=5257a869e7ecebeda32affa62cdca3fa51cad7e77a0e56ff536d0ce8e108d8bd
//
// where t is the unix timestamp at which the request was signed and v1 is the
// hex encoded HMAC-SHA256 of "<t>.<raw body>" keyed with the endpoint secret.
// Putting the timestamp inside the signed content lets receivers reject
// replayed requests.
const SignatureHeader = "X-Webhook-Signature"

// ErrInvalidSignature is wrapped by every verification failure.
var ErrInvalidSignature = errors.New("webhooks: invalid signature")

// Sign returns the value of the SignatureHeader for the given body.
func Sign(secret string, timestamp time.Time, body []byte) string {
	ts := timestamp.Unix()
	return fmt.Sprintf("t=%d,v1=%s", ts, computeMAC(secret, ts, body))
}

// Verify checks a SignatureHeader value against the raw request body.
// tolerance is the maximum allowed age of the signature; zero disables the
// check (not recommended outside of tests).
func Verify(secret, header string, body []byte, tolerance time.Duration, now time.Time) error {
	var (
		ts         int64
		haveTS     bool
		signatures []string
	)

	for _, part := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch key {
		case "t":
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return fmt.Errorf("%w: timestamp is not a number", ErrInvalidSignature)
			}
			ts, haveTS = parsed, true
		case "v1":
			signatures = append(signatures, value)
		}
	}

	if !haveTS {
		return fmt.Errorf("%w: missing timestamp", ErrInvalidSignature)
	}
	if len(signatures) == 0 {
		return fmt.Errorf("%w: missing v1 signature", ErrInvalidSignature)
	}

	if tolerance > 0 {
		age := now.Sub(time.Unix(ts, 0))
		if age < 0 {
			age = -age
		}
		if age > tolerance {
			return fmt.Errorf("%w: timestamp outside of tolerance", ErrInvalidSignature)
		}
	}

	expected := []byte(computeMAC(secret, ts, body))
	for _, sig := range signatures {
		if hmac.Equal(expected, []byte(sig)) {
			return nil
		}
	}
	return fmt.Errorf("%w: signature mismatch", ErrInvalidSignature)
}

func computeMAC(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
