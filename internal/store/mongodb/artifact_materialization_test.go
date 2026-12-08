//go:build integration

package mongodb

import (
	"github.com/koltsovdev/pandbox/internal/artifact"
)

func localTestImage(image string) artifact.LocalImage {
	return artifact.LocalImage{EngineID: "test-engine", ImageID: image, Platform: "linux/amd64"}
}
