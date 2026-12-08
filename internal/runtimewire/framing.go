package runtimewire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const MaxFrameBytes = 1 << 20

func WriteFrame(writer io.Writer, value any) error {
	contents, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode runtime frame: %w", err)
	}
	if len(contents) == 0 || len(contents) > MaxFrameBytes {
		return errors.New("runtime frame exceeds limit")
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(contents)))
	if _, err := writer.Write(header[:]); err != nil {
		return fmt.Errorf("write runtime frame header: %w", err)
	}
	if _, err := writer.Write(contents); err != nil {
		return fmt.Errorf("write runtime frame body: %w", err)
	}
	return nil
}

func ReadFrame(reader io.Reader, target any) error {
	var header [4]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length == 0 || length > MaxFrameBytes {
		return errors.New("invalid runtime frame length")
	}
	contents := make([]byte, length)
	if _, err := io.ReadFull(reader, contents); err != nil {
		return err
	}
	if err := json.Unmarshal(contents, target); err != nil {
		return fmt.Errorf("decode runtime frame: %w", err)
	}
	return nil
}
