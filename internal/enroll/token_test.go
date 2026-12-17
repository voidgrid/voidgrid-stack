package enroll

import (
	"bytes"
	"testing"
)

func TestTokenRoundTrip(t *testing.T) {
	secret, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	token, err := Parse(" " + Format(secret, []byte("cert")) + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(token.Secret, secret) || !token.Matches([]byte("cert")) || token.Matches([]byte("other")) {
		t.Error("the parsed token does not match what it was made from")
	}
	for _, bad := range []string{"", "vgst1-abc-def", "vbr1-aaaa-bbbb", "vgst1--"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q): want an error", bad)
		}
	}
}
