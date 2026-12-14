package tools

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// DefaultPinsInvalid is Default's preparation reason when the tool pins
// shipped with this Pandbox build cannot be used.
const DefaultPinsInvalid = "default_pins_invalid"

func (c ServiceConfig) defaultPins() (DefaultPins, error) {
	if c.DefaultPins != nil {
		return c.DefaultPins()
	}
	return ShippedDefaultPins()
}

// DefaultFirstTarget decides whether the canonical Default's next target
// comes from the tool pins shipped with this build instead of discovery. It
// holds on public catalog sources while nothing is published and no target
// other than this build's shipped one is stored. After the first
// publication, discovery owns every later target.
//
// Pass the stored row, before any read-side cleanup. The Worker sees that
// row; a projection that first dropped an unusable release would describe
// an existing installation as a first one.
//
// When the rule holds but the pins cannot be used, err is that one
// configuration error and nothing may be derived from the pins.
func DefaultFirstTarget(profile environment.Profile, config ServiceConfig) (DefaultPins, bool, error) {
	if profile.ID != environment.DefaultProfileID || profile.PendingDefinition != nil ||
		profile.Definition.PublicationDefinition() != environment.DefaultDefinition().PublicationDefinition() ||
		config.CatalogSources["tools"] != "" || profile.UnitReady != nil || profile.Ready != nil {
		return DefaultPins{}, false, nil
	}
	pins, err := config.defaultPins()
	target := profile.UnitDesired
	if err != nil {
		// Discovery dates every Latest target, so an undated stored target
		// can only be a shipped one, which this build cannot read either.
		if target == nil || target.ValidUntil.IsZero() {
			return DefaultPins{}, true, err
		}
		return DefaultPins{}, false, nil
	}
	if target != nil && !pins.ShippedTarget(*target) {
		return DefaultPins{}, false, nil
	}
	return pins, true, nil
}

// ShippedTarget reports whether target is Default's first target built from
// these pins: its tools are exactly the shipped selections for its
// platform, and nothing was observed for it. A zero date alone proves
// nothing.
func (p DefaultPins) ShippedTarget(target environment.Resolution) bool {
	if !target.ValidUntil.IsZero() || target.Composition == nil || len(target.Services) != 0 || target.Browser != nil ||
		target.Composition.Definition != environment.DefaultDefinition().PublicationDefinition() {
		return false
	}
	selections, err := p.Tools(target.Platform)
	if err != nil || len(selections) != len(target.Tools) {
		return false
	}
	for i, selection := range selections {
		// Both lists are sorted by tool id.
		if target.Tools[i] != selection.tool() {
			return false
		}
	}
	return true
}

// ShippedDefaultTarget reports whether r is the canonical Default's target
// built from this build's pins (config's, in tests). Only display and
// admission read it: such a target has no observation behind it, yet it is
// current until discovery replaces it. A zero date alone proves nothing;
// its tools must be the shipped selections for its platform.
func ShippedDefaultTarget(profile environment.Profile, r *environment.Resolution, config ServiceConfig) bool {
	if r == nil || profile.ID != environment.DefaultProfileID {
		return false
	}
	pins, err := config.defaultPins()
	return err == nil && pins.ShippedTarget(*r)
}

func (s PinnedSelection) tool() environment.Tool {
	return environment.Tool{ID: s.Tool, Backend: s.Backend, Version: s.Version, SourceIdentity: s.SourceIdentity, SourceDigest: s.Integrity}
}

// ProjectDefaultPinsFailure is Default's preparation while its first target
// needs pins this build cannot use. Nothing is stored for it: every reader
// derives it from the same build, and a corrected build prepares the
// untouched first target without a Retry.
func ProjectDefaultPinsFailure(profile environment.Profile, err error, now time.Time) environment.Profile {
	// The loader's error is the sentence: the broken file or tool of this
	// build and what the owner can do.
	reason := err.Error()
	identity, _ := json.Marshal([]any{profile.ID, profile.Revision, DefaultPinsInvalid, reason})
	profile.Preparation = &environment.Preparation{Identity: sha256Hex(identity), ProfileRevision: profile.Revision,
		State: "failed", Stage: "failed", ReasonCode: DefaultPinsInvalid, Reason: reason, ObservedAt: now}
	profile.Status, profile.Failure = "failed", reason
	return profile.PublicAt(now)
}

// resolveShippedComposition builds Default's first target from the shipped
// selections for the Worker's platform. Recipe and base ABI are the running
// Worker's, as for a discovered target; nothing was observed, so ValidUntil
// stays zero and no catalog revision is recorded.
func resolveShippedComposition(definition environment.Definition, pins DefaultPins, base unitProfileBase, now time.Time) (environment.Resolution, []ToolUnitJob, error) {
	selections, err := pins.Tools(base.Verification.Base.Platform)
	if err != nil {
		return environment.Resolution{}, nil, preparationError("default_pins_unusable", preparationStageResolving, "", err)
	}
	shipped := make(map[string]PinnedSelection, len(selections))
	for _, selection := range selections {
		shipped["tools:"+selection.Tool] = selection
	}
	return composeToolResolution(definition, base, now, func(key string, _ environment.Selector) (ComponentRelease, time.Time, int64, error) {
		selection, ok := shipped[key]
		if !ok {
			return ComponentRelease{}, time.Time{}, 0, preparationError("default_pins_unusable", preparationStageResolving, key, errors.New("no shipped selection for "+strings.TrimPrefix(key, "tools:")))
		}
		return selection.Release(), time.Time{}, 0, nil
	})
}
