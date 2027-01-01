package mobileview

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// ProfileServiceImage is one service's image as the builder last saw it. The
// image reference and the text of a reason stay on the server.
type ProfileServiceImage struct {
	ID            string               `json:"id"`
	Version       string               `json:"version"`
	State         string               `json:"state"`
	ReasonCode    string               `json:"reason_code,omitempty"`
	NextAttemptAt *time.Time           `json:"next_attempt_at,omitempty"`
	LastStart     *ProfileServiceStart `json:"last_start,omitempty"`
}

// ProfileServiceStart is the owner's own last sandbox start of the service.
type ProfileServiceStart struct {
	Outcome    string     `json:"outcome"`
	Stage      string     `json:"stage,omitempty"`
	ReasonCode string     `json:"reason_code,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	At         *time.Time `json:"at,omitempty"`
}

func serviceImages(images []environment.ServiceImageStatus) []ProfileServiceImage {
	var views []ProfileServiceImage
	for _, image := range images {
		view := ProfileServiceImage{ID: image.ID, Version: image.Version, State: Code(image.State),
			ReasonCode: Code(image.ReasonCode), NextAttemptAt: image.NextAttemptAt}
		if start := image.LastStart; start != nil {
			view.LastStart = &ProfileServiceStart{Outcome: Code(start.Outcome), Stage: Code(start.Stage),
				ReasonCode: Code(start.ReasonCode), ExitCode: start.ExitCode, At: start.At}
		}
		views = append(views, view)
	}
	return views
}

// serviceImagesRevision changes with any field a device reads in the
// profile, and with nothing else. Empty without service images.
func serviceImagesRevision(images []ProfileServiceImage) string {
	if len(images) == 0 {
		return ""
	}
	payload, _ := json.Marshal(images)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:8])
}
