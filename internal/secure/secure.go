// Package secure holds ID, key and signature helpers.
package secure

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"math/big"
)

const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// RandomString returns n characters from [a-z0-9] using crypto/rand.
func RandomString(n int) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(alphabet)))
	for i := range b {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		b[i] = alphabet[v.Int64()]
	}
	return string(b)
}

// NewID returns an identifier like "num_k3j2...".
func NewID(prefix string) string { return prefix + "_" + RandomString(20) }

// NewAPIKey returns a full API key and its displayable prefix.
func NewAPIKey() (key, prefix string) {
	key = "wai_" + RandomString(40)
	return key, key[:12]
}

func NewWebhookSecret() string { return "whsec_" + RandomString(40) }
func NewPairToken() string     { return "pt_" + RandomString(32) }

// Hash returns the hex SHA-256 of s. Keys, invites and pair tokens are stored hashed.
func Hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func Equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// Sign produces the X-WAI-Signature header value: t=<unix>,v1=<hex hmac-sha256(secret, "<t>.<body>")>.
func Sign(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.", ts)
	mac.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
}
