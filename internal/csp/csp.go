// Package csp carries the nonce of a request's Content-Security-Policy, which
// lets the editor's scripts add the styles it needs without allowing every inline
// style.
package csp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
)

type key struct{}

// NewNonce returns a fresh random value.
func NewNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// With returns ctx carrying the nonce.
func With(ctx context.Context, nonce string) context.Context {
	return context.WithValue(ctx, key{}, nonce)
}

// Nonce is the request's nonce, or "".
func Nonce(ctx context.Context) string {
	n, _ := ctx.Value(key{}).(string)
	return n
}
