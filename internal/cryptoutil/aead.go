package cryptoutil

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

type AEAD struct {
	cipher    cipher.AEAD
	digestKey [32]byte
}

func NewAEAD(key []byte) (*AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create AES-GCM: %w", err)
	}
	digestKey := sha256.Sum256(append([]byte("pandbox-keyed-digest-v1:"), key...))
	return &AEAD{cipher: aead, digestKey: digestKey}, nil
}

func (a *AEAD) Digest(domain string, value []byte) string {
	mac := hmac.New(sha256.New, a.digestKey[:])
	_, _ = mac.Write([]byte(domain))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write(value)
	return fmt.Sprintf("%x", mac.Sum(nil))
}

func (a *AEAD) Seal(plaintext, associatedData []byte) ([]byte, error) {
	if a == nil || a.cipher == nil {
		return nil, errors.New("cipher is not initialized")
	}
	nonce := make([]byte, a.cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	return a.cipher.Seal(nonce, nonce, plaintext, associatedData), nil
}

func (a *AEAD) Open(ciphertext, associatedData []byte) ([]byte, error) {
	if a == nil || a.cipher == nil {
		return nil, errors.New("cipher is not initialized")
	}
	nonceSize := a.cipher.NonceSize()
	if len(ciphertext) < nonceSize {
		return nil, errors.New("ciphertext is truncated")
	}
	plaintext, err := a.cipher.Open(nil, ciphertext[:nonceSize], ciphertext[nonceSize:], associatedData)
	if err != nil {
		return nil, errors.New("decrypt value")
	}
	return plaintext, nil
}
