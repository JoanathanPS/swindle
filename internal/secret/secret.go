// Package secret creates and hashes the random credentials workpool hands out.
//
// Credentials carry 256 bits of randomness, so a plain SHA-256 is enough to store
// them safely. Slow password hashes only help with guessable secrets.
package secret

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
)

// Prefixes make a leaked credential recognisable.
const (
	APIKey     = "wp_"
	JoinToken  = "wpj_"
	WorkerCred = "wpw_"
	AdminKey   = "wpa_"
)

// New returns a random credential with the given prefix.
func New(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error; it aborts instead
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// ID returns a short random identifier. It is not a secret.
func ID(prefix string) string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// Hash returns the form that is stored.
func Hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// Match compares a credential with a stored hash in constant time.
func Match(s, hash string) bool {
	return subtle.ConstantTimeCompare([]byte(Hash(s)), []byte(hash)) == 1
}
