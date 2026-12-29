package httpapi

import (
	"bytes"
	"cmp"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"

	"golang.org/x/image/draw"
)

func (api questionAPI) readQuestionImage(r *http.Request, owner string, number int64, index int) (string, []byte, error) {
	ctx := r.Context()
	preview := r.URL.Query().Get("preview")
	if preview != "card" && preview != "thumb" {
		return api.service.ReadQuestionImage(ctx, owner, r.PathValue("id"), number, index)
	}

	// Queue before reading up to 10 MiB per request. Release before writing to a slow client.
	select {
	case api.previewSlot <- struct{}{}:
		defer func() { <-api.previewSlot }()
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
	kind, data, err := api.service.ReadQuestionImage(ctx, owner, r.PathValue("id"), number, index)
	if err != nil || ctx.Err() != nil {
		return "", nil, cmp.Or(err, ctx.Err())
	}
	kind, data = questionPreview(kind, data, preview)
	return kind, data, nil
}

func canPreview(config image.Config, format string, data []byte) bool {
	w, h := config.Width, config.Height
	// Progressive 4:4:4 JPEG needs up to 15 bytes per pixel for coefficients and planes.
	// Allow for padded blocks, a 1200-square RGBA destination and encoding buffers.
	if w < 1 || h < 1 || w > 16384 || h > 16384 || w*h > 4_500_000 {
		return false
	}
	// Preserve browser orientation and color handling, and animated WebP.
	if format == "jpeg" && (config.ColorModel == color.CMYKModel || bytes.Contains(data, []byte("Exif\x00\x00"))) ||
		format == "webp" && len(data) > 20 && string(data[12:16]) == "VP8X" && data[20]&2 != 0 {
		return false
	}
	return true
}

func questionPreview(kind string, data []byte, preview string) (string, []byte) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || "image/"+format != kind || !canPreview(config, format, data) {
		return kind, data
	}
	w, h := config.Width, config.Height
	// image.Decode reads only the first frame of a GIF.
	src, decoded, err := image.Decode(bytes.NewReader(data))
	if err != nil || decoded != format || src.Bounds() != image.Rect(0, 0, w, h) {
		return kind, data
	}
	limit := 1200
	if preview == "thumb" {
		limit = 288
		// Match the strip's top-aligned crop instead of shrinking a long screenshot to a sliver.
		if 2*h >= 5*w {
			h = w
		}
	}
	side := max(w, h)
	size := min(limit, side)
	width := max(1, (w*size+side/2)/side)
	height := max(1, (h*size+side/2)/side)
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, image.Rect(0, 0, w, h), draw.Src, nil)

	var out bytes.Buffer
	opaque := dst.Opaque()
	if !opaque || preview == "card" {
		if err := png.Encode(&out, dst); err != nil {
			return kind, data
		}
		if !opaque || out.Len() <= 150_000 {
			if out.Len() < len(data) {
				return "image/png", out.Bytes()
			}
			return kind, data
		}
		out = bytes.Buffer{}
	}
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 85}); err != nil || out.Len() >= len(data) {
		return kind, data
	}
	return "image/jpeg", out.Bytes()
}
