package integrationicons

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func TestNormalizeRasterIcons(t *testing.T) {
	frame := image.NewNRGBA(image.Rect(0, 0, 512, 128))
	frame.SetNRGBA(20, 20, color.NRGBA{R: 230, A: 140})
	var pngInput, jpegInput bytes.Buffer
	if err := png.Encode(&pngInput, frame); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&jpegInput, frame, nil); err != nil {
		t.Fatal(err)
	}
	webpInput, err := base64.StdEncoding.DecodeString("UklGRlwAAABXRUJQVlA4WAoAAAAQAAAAAwAAAgAAQUxQSA0AAAAA//8AAP//AAD//wAAAFZQOCAoAAAAcAEAnQEqBAADAAFAJiWMAnQBQAAA/vDW7h3eU7y0Rfn+NWsEfP38AA==")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name        string
		input       []byte
		size        image.Point
		transparent bool
	}{
		{"PNG", pngInput.Bytes(), image.Pt(256, 64), true},
		{"JPEG", jpegInput.Bytes(), image.Pt(256, 64), false},
		{"WebP", webpInput, image.Pt(4, 3), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			icon, err := Normalize(tt.input)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := png.Decode(bytes.NewReader(icon.PNG))
			if err != nil || decoded.Bounds().Size() != tt.size {
				t.Fatalf("invalid normalized PNG: %v", err)
			}
			_, _, _, alpha := decoded.At(tt.size.X-1, 0).RGBA()
			if (alpha == 0) != tt.transparent || icon.Version != fmt.Sprintf("%x", sha256.Sum256(icon.PNG)) || len(icon.PNG) > MaxPNG {
				t.Fatal("wrong transparency, content hash or output size")
			}
		})
	}
	// VP8X can declare a different canvas from the VP8 image nested in it.
	mismatch := bytes.Clone(webpInput)
	mismatch[24] = 7
	if cfg, format, err := image.DecodeConfig(bytes.NewReader(mismatch)); err != nil || format != "webp" || cfg.Width != 8 {
		t.Fatalf("invalid mismatch fixture: %+v %s %v", cfg, format, err)
	}
	if _, err := Normalize(mismatch); err != ErrImage {
		t.Fatalf("WebP canvas mismatch = %v", err)
	}
	var oversized bytes.Buffer
	if err := png.Encode(&oversized, image.NewNRGBA(image.Rect(0, 0, 1025, 1))); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		input []byte
		want  error
	}{
		{[]byte("<svg/>"), ErrFormat},
		{[]byte("unrecognized content"), ErrFormat},
		{pngInput.Bytes()[:40], ErrImage},
		{oversized.Bytes(), ErrDimensions},
		{make([]byte, MaxInput+1), ErrSize},
	} {
		if _, err := Normalize(tt.input); err != tt.want {
			t.Errorf("input length %d: %v, want %v", len(tt.input), err, tt.want)
		}
	}
}
