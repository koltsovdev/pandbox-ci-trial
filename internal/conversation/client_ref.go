package conversation

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
)

// A client reference (client_ref) is an opaque value a client chooses for
// one logical send and sends with it (POST .../messages, frozen with its
// Idempotency-Key). It comes back on the message and on its user.input
// event, so a client can match its own pending row to the stored message
// before or without the 202. It is a correlation hint, not an identity:
// the server neither enforces nor promises uniqueness, and the message ID
// stays the identity (docs/conversation-contract.md).
var clientRefPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// validClientRef: absent, or a reference of the documented form that is not
// the request's idempotency key (a key on read routes is replay material).
func validClientRef(ref, key string) bool {
	return ref == "" || clientRefPattern.MatchString(ref) && ref != key
}

// withClientRef adds a client reference to a send fingerprint: a repeat of
// the key with another reference is another request. Without one the
// fingerprint is unchanged, byte for byte.
func withClientRef(fingerprint, ref string) string {
	if ref == "" {
		return fingerprint
	}
	sum := sha256.Sum256([]byte(fingerprint + "\x00client_ref\x00" + ref))
	return hex.EncodeToString(sum[:])
}
