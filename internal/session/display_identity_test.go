package session

import (
	"errors"
	"strings"
	"testing"
)

func TestDisplayIdentityCatalog(t *testing.T) {
	names := DisplayNames()
	palette := DisplayPalette()
	if len(names) < 40 || len(palette) < 40 {
		t.Fatalf("catalog sizes = names %d, colors %d; want at least 40", len(names), len(palette))
	}
	forbidden := map[string]bool{"mercury": true, "venus": true, "earth": true, "mars": true, "jupiter": true, "saturn": true, "uranus": true, "neptune": true}
	seenNames := map[string]bool{}
	for _, name := range names {
		if name != strings.ToLower(name) || forbidden[name] || seenNames[name] {
			t.Fatalf("invalid display name %q", name)
		}
		seenNames[name] = true
	}
	seenColors := map[string]bool{}
	for _, color := range palette {
		if seenColors[color.ColorKey] || color.PaletteVersion != DisplayPaletteVersion || color.Background == "" || color.Foreground == "" {
			t.Fatalf("invalid palette entry %+v", color)
		}
		seenColors[color.ColorKey] = true
		resolved, ok := ResolveDisplayIdentity(color)
		if !ok || resolved != color {
			t.Fatalf("ResolveDisplayIdentity(%+v) = %+v, %v", color, resolved, ok)
		}
		background := colorByKey(color.ColorKey)
		luminance := relativeLuminance(background.RGB)
		contrast := (luminance + 0.05) / 0.05
		if color.Foreground == "#ffffff" {
			contrast = 1.05 / (luminance + 0.05)
		}
		if contrast < 4.5 {
			t.Fatalf("badge %s contrast = %.2f; want >= 4.5", color.ColorKey, contrast)
		}
	}
}

func TestAssignDisplayIdentity(t *testing.T) {
	occupied := []DisplayIdentity{}
	slots := map[int]bool{}
	seenNames := map[string]bool{}
	seenColors := map[string]bool{}
	for index := 0; index < SandboxLimit; index++ {
		identity, slot, err := AssignDisplayIdentity(occupied, slots)
		if err != nil {
			t.Fatalf("assignment %d: %v", index, err)
		}
		if slot != index || seenNames[identity.Name] || seenColors[identity.ColorKey] {
			t.Fatalf("assignment %d = %+v slot %d", index, identity, slot)
		}
		seenNames[identity.Name], seenColors[identity.ColorKey], slots[slot] = true, true, true
		occupied = append(occupied, identity)
	}
	_, _, err := AssignDisplayIdentity(occupied, slots)
	var limit *SandboxLimitError
	if !errors.As(err, &limit) || limit.Limit != SandboxLimit {
		t.Fatalf("33rd assignment error = %v", err)
	}
}

func TestAssignDisplayIdentityUsesStableMaximumDistance(t *testing.T) {
	first, _, err := AssignDisplayIdentity(nil, map[int]bool{})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := AssignDisplayIdentity([]DisplayIdentity{first}, map[int]bool{0: true})
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := AssignDisplayIdentity([]DisplayIdentity{first}, map[int]bool{0: true})
	if err != nil || second.ColorKey != again.ColorKey {
		t.Fatalf("selection is not stable: %+v %+v %v", second, again, err)
	}
}
