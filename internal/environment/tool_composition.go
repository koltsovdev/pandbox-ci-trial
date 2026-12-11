package environment

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/koltsovdev/pandbox/internal/artifact"
)

// ToolComposition is desired and published alongside the legacy image
// bindings. Older executables continue to read their own Ready and Desired.
// A desired composition names jobs only. Publication freezes the exact mounts.
type ToolComposition struct {
	Definition   string                        `bson:"definition" json:"-"`
	Verification artifact.ToolUnitVerification `bson:"verification" json:"-"`
	Keys         []string                      `bson:"keys" json:"-"`
	Units        []artifact.ToolUnit           `bson:"units,omitempty" json:"-"`
}

func (c ToolComposition) Ready() bool {
	if c.Verification.Base.Validate() != nil || c.Verification.Runtime == "" || c.Verification.Policy == "" ||
		c.Definition == "" || len(c.Keys) != len(c.Units) {
		return false
	}
	for i, unit := range c.Units {
		if unit.QueueKey != c.Keys[i] || unit.EngineID != c.Verification.Base.EngineID ||
			unit.Verification != c.Verification.Key(unit.InstallKey) {
			return false
		}
	}
	_, err := artifact.ComposeToolLaunch(c.Units)
	return err == nil
}

func (r Resolution) toolCompositionIdentity() (buildKey, fingerprint string, err error) {
	composition := r.Composition
	if composition.Verification.Base != r.LocalImage ||
		r.LocalImage.Validate() != nil || r.LocalImage.Platform != r.Platform || r.LocalImage.ImageID != r.WorkspaceImage {
		return "", "", errors.New("tool composition requires the exact local base")
	}
	buildKey, err = hash(struct {
		Verification artifact.ToolUnitVerification
		Keys         []string
	}{composition.Verification, composition.Keys})
	if err != nil {
		return "", "", err
	}
	fingerprint, err = hash(struct {
		BuildKey string
		Services []Service
	}{buildKey, r.Services})
	return buildKey, fingerprint, err
}

func (p Profile) PublishedComposition() *Resolution {
	r := p.UnitReady
	if r == nil || r.Composition == nil || r.Composition.Definition != p.Definition.PublicationDefinition() || !r.Composition.Ready() {
		return nil
	}
	key, fingerprint, err := r.Identity()
	if err != nil || key != r.WorkspaceBuildKey || fingerprint != r.EnvironmentFingerprint {
		return nil
	}
	return r
}

func (p Profile) DesiredComposition() *Resolution {
	r := p.UnitDesired
	if r == nil || r.Composition == nil || r.Composition.Definition != p.TargetDefinition().PublicationDefinition() {
		return nil
	}
	return r
}

func (r Resolution) FrozenToolUnits() []artifact.ToolUnit {
	if r.Composition == nil {
		return nil
	}
	units := slices.Clone(r.Composition.Units)
	for i := range units {
		units[i] = units[i].Clone()
	}
	return units
}

func (r Resolution) FreezeForSession() Resolution {
	if r.Composition != nil {
		// A previous Manager only understands a full workspace image. Leaving
		// that binding empty makes a downgrade refuse a pending Create before
		// it can start the base without the frozen mounts.
		r.LocalImage = artifact.LocalImage{}
		r.WorkspaceImage = ""
	}
	return r
}

func (r Resolution) FrozenSandboxImage() artifact.LocalImage {
	if r.Composition != nil {
		return r.Composition.Verification.Base
	}
	return r.LocalImage
}

func (r Resolution) MarshalJSON() ([]byte, error) {
	if r.Composition != nil {
		r.LocalImage = r.FrozenSandboxImage()
		r.WorkspaceImage = r.LocalImage.ImageID
	}
	type publicResolution Resolution
	return json.Marshal(publicResolution(r))
}
