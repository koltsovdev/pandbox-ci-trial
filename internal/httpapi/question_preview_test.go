package httpapi

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"log/slog"
	"net/http/httptest"
	"testing"
	"testing/synctest"
)

type savedQuestionImage struct {
	QuestionService
	data []byte
}

func (s savedQuestionImage) ReadQuestionImage(context.Context, string, string, int64, int) (string, []byte, error) {
	return "image/png", s.data, nil
}

func TestQuestionPreview(t *testing.T) {
	// A saved image needs no additional metadata to serve either preview.
	img := image.NewNRGBA(image.Rect(0, 0, 1440, 900))
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var input bytes.Buffer
	encode := func() {
		input.Reset()
		encoder := png.Encoder{CompressionLevel: png.NoCompression}
		if err := encoder.Encode(&input, img); err != nil {
			t.Fatal(err)
		}
	}
	encode()
	check := func(query, kind string, w, h int) {
		t.Helper()
		api := questionAPI{service: savedQuestionImage{data: input.Bytes()}, previewSlot: make(chan struct{}, 1)}
		r := httptest.NewRequest("GET", "/images/0"+query, nil)
		r.SetPathValue("index", "0")
		r.SetPathValue("number", "1")
		response := httptest.NewRecorder()
		api.image(response, r, "owner")
		if response.Code != 200 || response.Header().Get("Content-Type") != kind || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(response.Code, response.Header())
		}
		if query == "" {
			if !bytes.Equal(input.Bytes(), response.Body.Bytes()) {
				t.Fatal("original changed")
			}
		} else if response.Body.Len() >= input.Len() {
			t.Fatal("preview did not save bytes")
		}
		config, _, err := image.DecodeConfig(response.Body)
		if err != nil || config.Width != w || config.Height != h {
			t.Fatal(config, err)
		}
	}
	check("", "image/png", 1440, 900)
	check("?preview=card", "image/png", 1200, 750)
	check("?preview=thumb", "image/jpeg", 288, 180)

	// A high-entropy card exceeds the PNG budget. Transparency takes priority.
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = byte(i * i >> 12)
	}
	encode()
	check("?preview=card", "image/jpeg", 1200, 750)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 128
	}
	encode()
	check("?preview=card", "image/png", 1200, 750)
	check("?preview=thumb", "image/png", 288, 180)
}

func TestQuestionPreviewUsesTopOfFirstGIFFrame(t *testing.T) {
	frame := func() *image.Paletted {
		return image.NewPaletted(image.Rect(0, 0, 400, 1200), color.Palette{color.Black, color.White})
	}
	first := frame()
	for i := range first.Pix[:400*400] {
		first.Pix[i] = 1
	}
	var data bytes.Buffer
	if err := gif.EncodeAll(&data, &gif.GIF{Image: []*image.Paletted{first, frame()}, Delay: []int{5, 5}}); err != nil {
		t.Fatal(err)
	}
	kind, preview := questionPreview("image/gif", data.Bytes(), "thumb")
	img, _, err := image.Decode(bytes.NewReader(preview))
	if err != nil || kind != "image/jpeg" || img.Bounds() != image.Rect(0, 0, 288, 288) {
		t.Fatal(kind, err)
	}
	if r, _, _, _ := img.At(144, 280).RGBA(); r < 60000 {
		t.Fatal("expected the white top of the first frame")
	}
}

func TestQuestionPreviewLimitsBeforeDecode(t *testing.T) {
	for _, tc := range []struct {
		format string
		config image.Config
		header string
	}{
		{"png", image.Config{Width: 3840, Height: 2160}, ""},
		{"png", image.Config{Width: 1, Height: 20000}, ""},
		{"jpeg", image.Config{Width: 800, Height: 600, ColorModel: color.CMYKModel}, ""},
		{"jpeg", image.Config{Width: 800, Height: 600}, "\xff\xd8\xff\xe1\x00\x22Exif\x00\x00II\x2a\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00"},
		{"webp", image.Config{Width: 800, Height: 600}, "RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02"},
	} {
		if canPreview(tc.config, tc.format, []byte(tc.header)) {
			t.Errorf("would decode %s %v", tc.format, tc.config)
		}
	}
	// An unreadable or smaller original passes through unchanged.
	var tiny bytes.Buffer
	if err := png.Encode(&tiny, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	for _, input := range [][]byte{tiny.Bytes(), []byte("broken")} {
		if kind, b := questionPreview("image/png", input, "thumb"); kind != "image/png" || !bytes.Equal(b, input) {
			t.Fatal("original changed")
		}
	}
}

func TestQuestionPreviewCancellationWhileQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := questionAPI{previewSlot: make(chan struct{}, 1)}
		api.previewSlot <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			r := httptest.NewRequestWithContext(ctx, "GET", "/?preview=card", nil)
			_, _, err := api.readQuestionImage(r, "owner", 1, 0)
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}

func TestQuestionPreviewCancellationReturnsUnavailableWithoutLogging(t *testing.T) {
	api := questionAPI{previewSlot: make(chan struct{}, 1)}
	api.previewSlot <- struct{}{}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), loggerContextKey{}, logger))
	r := httptest.NewRequestWithContext(ctx, "GET", "/images/0?preview=thumb", nil)
	r.SetPathValue("number", "1")
	r.SetPathValue("index", "0")
	w := httptest.NewRecorder()
	cancel()
	api.image(w, r, "owner")
	if logs.Len() != 0 || w.Code != 503 || errorCode(t, w) != "image_unavailable" {
		t.Fatalf("unexpected canceled preview result: log=%q status=%d body=%q", logs.String(), w.Code, w.Body.String())
	}
}
