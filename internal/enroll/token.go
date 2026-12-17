// Package enroll formats and parses the join token an agent registers with.
//
// A token is "vgst1-<secret>-<pin>". The secret proves to the server that the
// agent was given the token. The pin is the first 16 bytes of SHA-256 over the
// registration port's certificate, so the agent knows it reached that server and
// nothing in between, with no certificate authority or domain name involved.
package enroll

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"strings"
)

const (
	prefix = "vgst1"
	// SecretLen is the length of a token's secret in bytes.
	SecretLen = 20
	pinLen    = 16
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// ErrMalformed is text that is not a join token.
var ErrMalformed = errors.New("malformed join token")

// NewSecret returns a fresh random secret.
func NewSecret() ([]byte, error) {
	s := make([]byte, SecretLen)
	_, err := rand.Read(s)
	return s, err
}

// Format builds the token that is copied from the server to an agent.
func Format(secret, serverCertDER []byte) string {
	sum := sha256.Sum256(serverCertDER)
	return prefix + "-" + strings.ToLower(b32.EncodeToString(secret)) + "-" + hex.EncodeToString(sum[:pinLen])
}

// Token is a parsed join token.
type Token struct {
	Secret []byte
	pin    []byte
}

// Parse validates and splits a join token.
func Parse(s string) (Token, error) {
	parts := strings.Split(strings.TrimSpace(s), "-")
	if len(parts) != 3 || parts[0] != prefix {
		return Token{}, ErrMalformed
	}
	secret, err := b32.DecodeString(strings.ToUpper(parts[1]))
	if err != nil || len(secret) != SecretLen {
		return Token{}, ErrMalformed
	}
	pin, err := hex.DecodeString(parts[2])
	if err != nil || len(pin) != pinLen {
		return Token{}, ErrMalformed
	}
	return Token{Secret: secret, pin: pin}, nil
}

// Matches reports whether certDER is the certificate the token pins.
func (t Token) Matches(certDER []byte) bool {
	sum := sha256.Sum256(certDER)
	return subtle.ConstantTimeCompare(sum[:pinLen], t.pin) == 1
}
