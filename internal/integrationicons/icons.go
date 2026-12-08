package integrationicons

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	_ "image/jpeg"
	"image/png"
	"io/fs"
	"slices"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	OwnerAvatar   = "owner"
	MaxInput      = 1 << 20
	MaxPNG        = 320 << 10
	maxInputSide  = 1024
	maxOutputSide = 256
)

var (
	ErrFormat     = errors.New("use a PNG, WebP or JPEG image")
	ErrDimensions = errors.New("image dimensions must be between 1 and 1024 pixels")
	ErrImage      = errors.New("the image could not be decoded")
	ErrSize       = errors.New("the image exceeds the size limit")
)

var services = []string{"github", "gitlab", "claude", "codex", "openai", "mattermost"}

func Services() []string         { return slices.Clone(services) }
func Slots() []string            { return append(Services(), OwnerAvatar) }
func ValidSlot(slot string) bool { return slot == OwnerAvatar || slices.Contains(services, slot) }

func AgentPath(service string) string {
	switch service {
	case "claude", "codex":
		return "/agent-icons/" + service + ".png"
	default:
		return ""
	}
}

type Image struct {
	PNG     []byte `bson:"png"`
	Version string `bson:"version"`
}

func newImage(data []byte) Image {
	digest := sha256.Sum256(data)
	return Image{PNG: data, Version: hex.EncodeToString(digest[:])}
}

func Normalize(raw []byte) (Image, error) {
	if len(raw) > MaxInput {
		return Image{}, ErrSize
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if format == "" && errors.Is(err, image.ErrFormat) {
		return Image{}, ErrFormat
	}
	if err != nil {
		return Image{}, ErrImage
	}
	switch format {
	case "png", "jpeg", "webp":
	default:
		return Image{}, ErrFormat
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxInputSide || cfg.Height > maxInputSide {
		return Image{}, ErrDimensions
	}
	source, decoded, err := image.Decode(bytes.NewReader(raw))
	if err != nil || decoded != format || source.Bounds().Size() != image.Pt(cfg.Width, cfg.Height) {
		return Image{}, ErrImage
	}
	width, height := cfg.Width, cfg.Height
	if side := max(width, height); side > maxOutputSide {
		width = max(1, (width*maxOutputSide+side/2)/side)
		height = max(1, (height*maxOutputSide+side/2)/side)
	}
	frame := image.NewNRGBA(image.Rect(0, 0, width, height))
	draw.ApproxBiLinear.Scale(frame, frame.Bounds(), source, source.Bounds(), draw.Src, nil)
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, frame); err != nil {
		return Image{}, ErrImage
	}
	if encoded.Len() > MaxPNG {
		return Image{}, ErrSize
	}
	return newImage(encoded.Bytes()), nil
}

type Store interface {
	IntegrationIconVersions(context.Context, string) (map[string]string, error)
	LoadIntegrationIcon(context.Context, string, string) (Image, error)
	SaveIntegrationIcon(context.Context, string, string, Image) error
	ResetIntegrationIcon(context.Context, string, string) error
}

type Library struct {
	Store    Store
	owner    string
	defaults map[string]Image
	agents   map[string]*agentImageSlot
}

func New(store Store, web fs.FS, owner string) *Library {
	library := &Library{
		Store: store, owner: owner, defaults: make(map[string]Image, 2),
		agents: map[string]*agentImageSlot{"claude": {}, "codex": {}},
	}
	if web == nil {
		return library
	}
	for service := range library.agents {
		data, err := fs.ReadFile(web, AgentPath(service)[1:])
		if err == nil && len(data) > 0 && len(data) <= MaxPNG {
			library.defaults[service] = newImage(data)
		}
	}
	return library
}

func (l *Library) Default(service string) Image { return l.defaults[service] }
