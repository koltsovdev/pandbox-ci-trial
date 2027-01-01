package mobilefeed

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"

	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

var (
	ErrCursor = errors.New("invalid feed cursor")
	ErrStale  = errors.New("tool detail stale")
	// ErrPosition: a place to read around above the published events.
	ErrPosition = errors.New("feed position is not published")
)

// One schema byte, two big-endian uint64 fields and a checksum.
const (
	cursorSeqAt         = 1
	cursorOffsetAt      = cursorSeqAt + 8
	cursorChecksumAt    = cursorOffsetAt + 8
	cursorChecksumBytes = 16
	cursorBytes         = cursorChecksumAt + cursorChecksumBytes
)

// Cursor bytes are opaque. The checksum catches accidental reuse across
// conversations and read purposes. All values still need validation, and
// authorization is independent of the cursor on every request.
type position struct {
	seq    uint64
	offset uint64
}

func (p position) encode(id, purpose string) string {
	var raw [cursorBytes]byte
	raw[0] = v.FeedSchema
	binary.BigEndian.PutUint64(raw[cursorSeqAt:], p.seq)
	binary.BigEndian.PutUint64(raw[cursorOffsetAt:], p.offset)
	sum := sha256.Sum256(append(raw[:cursorChecksumAt:cursorChecksumAt], purpose+"\x00"+id...))
	copy(raw[cursorChecksumAt:], sum[:cursorChecksumBytes])
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

func decode(id, purpose, value string) (p position, version int, err error) {
	if len(value) != base64.RawURLEncoding.EncodedLen(cursorBytes) {
		return p, 0, ErrCursor
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(raw) != cursorBytes {
		return p, 0, ErrCursor
	}
	sum := sha256.Sum256(append(raw[:cursorChecksumAt:cursorChecksumAt], purpose+"\x00"+id...))
	if string(sum[:cursorChecksumBytes]) != string(raw[cursorChecksumAt:]) {
		return p, 0, ErrCursor
	}
	p = position{binary.BigEndian.Uint64(raw[cursorSeqAt:]), binary.BigEndian.Uint64(raw[cursorOffsetAt:])}
	if p.seq > math.MaxInt64 || p.offset > math.MaxInt64 {
		return position{}, 0, ErrCursor
	}
	return p, int(raw[0]), nil
}
