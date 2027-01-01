package conversation

import (
	"bytes"
	"encoding/binary"
)

// DecodeConfig can succeed before the writer finishes. Check the container
// without expanding pixels. Bytes after the end are allowed.
func imageHasEnd(data []byte, format string) bool {
	switch format {
	case "png":
		// Skip whole chunks so an embedded image cannot supply the end.
		for pos := 8; pos+12 <= len(data); {
			size := binary.BigEndian.Uint32(data[pos:])
			if size > uint32(len(data)-pos-12) {
				return false
			}
			if string(data[pos+4:pos+8]) == "IEND" {
				return size == 0 && binary.BigEndian.Uint32(data[pos+8:]) == 0xae426082
			}
			pos += 12 + int(size)
		}
		return false
	case "jpeg":
		// Skip metadata, which may contain a thumbnail with its own end marker.
		for pos := 2; pos+4 <= len(data) && data[pos] == 0xff; {
			marker := data[pos+1]
			if marker == 0xff {
				pos++
				continue
			}
			pos += 2 + int(binary.BigEndian.Uint16(data[pos+2:]))
			if marker == 0xda { // Start of scan.
				return pos < len(data) && bytes.Contains(data[pos+1:], []byte{0xff, 0xd9})
			}
		}
		return false
	case "gif":
		return gifHasTrailer(data)
	case "webp":
		return len(data) >= 8 && binary.LittleEndian.Uint32(data[4:]) <= uint32(len(data)-8)
	}
	return true // DecodeConfig or the format check rejects unknown formats.
}

// A trailer byte inside a palette or compressed data is not a block boundary.
func gifHasTrailer(data []byte) bool {
	paletteBytes := func(flags byte) int {
		if flags&0x80 == 0 {
			return 0
		}
		return 6 << (flags & 7)
	}
	if len(data) < 13 {
		return false
	}
	seenFrame := false
	for pos := 13 + paletteBytes(data[10]); pos < len(data); {
		switch data[pos] {
		case 0x3b:
			return seenFrame
		case 0x21: // Extension and label.
			pos += 2
		case 0x2c: // Image descriptor, optional local palette and LZW code size.
			if pos+10 > len(data) {
				return false
			}
			pos += 11 + paletteBytes(data[pos+9])
			seenFrame = true
		default:
			return false
		}
		// Skip length-prefixed sub-blocks through the zero terminator.
		for pos < len(data) && data[pos] != 0 {
			pos += 1 + int(data[pos])
		}
		pos++
	}
	return false
}
