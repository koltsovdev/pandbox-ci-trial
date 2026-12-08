package cryptoutil

import (
	"bytes"
	"testing"
)

func TestAEADRoundTripAndContextBinding(t *testing.T) {
	aead, err := NewAEAD(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := aead.Seal([]byte("secret"), []byte("credential:test"))
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := aead.Open(ciphertext, []byte("credential:test"))
	if err != nil || string(plaintext) != "secret" {
		t.Fatalf("Open() = %q, %v", plaintext, err)
	}
	if _, err := aead.Open(ciphertext, []byte("other")); err == nil {
		t.Fatal("Open with different associated data succeeded")
	}
}
