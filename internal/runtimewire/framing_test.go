package runtimewire

import (
	"bytes"
	"strings"
	"testing"
)

func TestFrameRoundTripPreservesUnicode(t *testing.T) {
	var encoded bytes.Buffer
	input := map[string]any{"type": "test", "value": "Hello ø 🌍"}
	if err := WriteFrame(&encoded, input); err != nil {
		t.Fatal(err)
	}
	var output map[string]any
	if err := ReadFrame(&encoded, &output); err != nil {
		t.Fatal(err)
	}
	if output["value"] != input["value"] {
		t.Fatalf("decoded value = %q", output["value"])
	}
}

func TestFrameLimitIsEnforcedBeforeWrite(t *testing.T) {
	if err := WriteFrame(&bytes.Buffer{}, map[string]string{"value": strings.Repeat("x", MaxFrameBytes)}); err == nil {
		t.Fatal("oversized frame was accepted")
	}
}
