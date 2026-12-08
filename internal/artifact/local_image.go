// Package artifact defines the immutable identity of images in one Engine.
package artifact

import (
	"errors"
	"regexp"
	"strings"
)

// LocalImage identifies a materialized image by its inspected Engine identity,
// never a mutable tag or a remote registry reference.
// Engine identity is part of the binding: the same ID on another Engine is not available here.
type LocalImage struct {
	EngineID string `json:"engine_id" bson:"engine_id"`
	ImageID  string `json:"image_id" bson:"image_id"`
	Platform string `json:"platform" bson:"platform"`
}

var imageID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func (i LocalImage) Validate() error {
	if strings.TrimSpace(i.EngineID) == "" || strings.TrimSpace(i.EngineID) != i.EngineID {
		return errors.New("local image Engine identity is required")
	}
	if !imageID.MatchString(i.ImageID) {
		return errors.New("local image requires a full Engine image ID")
	}
	if i.Platform != "linux/amd64" && i.Platform != "linux/arm64" {
		return errors.New("local image requires a supported native platform")
	}
	return nil
}

// Ref names the exact managed artifact generation a consumer intends to use.
// A zero Generation means the consumer recorded the binding before
// generations were part of it; the exact LocalImage still has to match.
type Ref struct {
	BuildKey   string     `json:"build_key" bson:"build_key"`
	Generation int64      `json:"generation,omitempty" bson:"generation,omitempty"`
	LocalImage LocalImage `json:"local_image" bson:"local_image"`
}
