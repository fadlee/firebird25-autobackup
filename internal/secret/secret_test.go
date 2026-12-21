package secret

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	for name, key := range map[string]string{
		"hex":    strings.Repeat("ab", 32),
		"base64": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
	} {
		t.Run(name, func(t *testing.T) {
			b, err := New(key)
			if err != nil {
				t.Fatal(err)
			}
			a, err := b.Seal([]byte("s3cret"))
			if err != nil {
				t.Fatal(err)
			}
			c, _ := b.Seal([]byte("s3cret"))
			if bytes.Equal(a, c) {
				t.Fatal("nonce must differ per value")
			}
			if bytes.Contains(a, []byte("s3cret")) {
				t.Fatal("plaintext visible")
			}
			got, err := b.Open(a)
			if err != nil || string(got) != "s3cret" {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestWrongAndMissingKey(t *testing.T) {
	a, _ := New(strings.Repeat("01", 32))
	b, _ := New(strings.Repeat("02", 32))
	sealed, _ := a.Seal([]byte("x"))
	if _, err := b.Open(sealed); err == nil {
		t.Fatal("wrong key must fail")
	}
	none, err := New("")
	if err != nil || none.Ready() {
		t.Fatal("empty key: no error, not ready")
	}
	if _, err := none.Seal([]byte("x")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("got %v", err)
	}
	if bad, err := New("too-short"); err == nil || bad.Ready() {
		t.Fatal("short key must be rejected")
	}
}
