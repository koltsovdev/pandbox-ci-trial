package session

import (
	"errors"
	"strings"
	"testing"
)

func TestDisplayIdentityCatalog(t *testing.T) {
	palette := DisplayPalette()
	if len(palette) < 40 {
		t.Fatalf("catalog has %d colors; want at least 40", len(palette))
	}
	for _, set := range nameSets {
		seenNames := map[string]bool{}
		for _, name := range set.names {
			if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz") != "" || seenNames[name] {
				t.Fatalf("invalid %s name %q", set.Key, name)
			}
			seenNames[name] = true
		}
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

func firstName(int) int { return 0 }

func lastName(n int) int { return n - 1 }

func occupy(t *testing.T, limit int, nameSet string) []DisplayIdentity {
	t.Helper()
	occupied := []DisplayIdentity{}
	slots := map[int]bool{}
	for index := range limit {
		identity, slot, err := AssignDisplayIdentity(occupied, slots, limit, nameSet, lastName)
		if err != nil || slot != index {
			t.Fatalf("assignment %d = %+v slot %d: %v", index, identity, slot, err)
		}
		slots[slot] = true
		occupied = append(occupied, identity)
	}
	_, _, err := AssignDisplayIdentity(occupied, slots, limit, nameSet, lastName)
	var full *SandboxLimitError
	if !errors.As(err, &full) || full.Limit != limit {
		t.Fatalf("assignment over %d: %v", limit, err)
	}
	return occupied
}

func TestAssignDisplayIdentityUpToTheMaximum(t *testing.T) {
	occupy(t, DefaultSandboxLimit, DefaultNameSet)
	occupied := occupy(t, MaxSandboxLimit, "nato")
	names, colors := map[string]bool{}, map[string]int{}
	for index, identity := range occupied {
		if index < len(displayColors) && colors[identity.ColorKey] > 0 {
			t.Fatalf("color %s repeats at %d while others are free", identity.ColorKey, index)
		}
		names[identity.Name] = true
		colors[identity.ColorKey]++
	}
	if len(names) != MaxSandboxLimit || !names["zulu4"] {
		t.Fatalf("%d names of %d sandboxes: %v", len(names), MaxSandboxLimit, names)
	}
	for _, color := range displayColors {
		if uses := colors[color.Key]; uses < 2 || uses > 3 {
			t.Fatalf("color %s is used %d times", color.Key, uses)
		}
	}
}

func TestFreeNameStaysInTheRound(t *testing.T) {
	nato := nameSets[1].names
	taken := func(names ...string) map[string]bool {
		used := map[string]bool{}
		for _, name := range names {
			used[name] = true
		}
		return used
	}
	for _, test := range []struct {
		name, first, last string
		used              map[string]bool
	}{
		{"the first five", "alpha", "echo", nil},
		{"the next free one joins", "alpha", "foxtrot", taken("bravo")},
		{"other names do not count", "alpha", "echo", taken("io", "mars", "alpha2")},
		{"fewer than five left", "yankee", "zulu", taken(nato[:24]...)},
		{"the next round", "alpha2", "echo2", taken(nato...)},
	} {
		if first, last := freeName("nato", test.used, firstName), freeName("nato", test.used, lastName); first != test.first || last != test.last {
			t.Errorf("%s: %s to %s, want %s to %s", test.name, first, last, test.first, test.last)
		}
	}
}

func TestAssignDisplayIdentityUsesStableMaximumDistance(t *testing.T) {
	first, _, err := AssignDisplayIdentity(nil, map[int]bool{}, DefaultSandboxLimit, DefaultNameSet, firstName)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := AssignDisplayIdentity([]DisplayIdentity{first}, map[int]bool{0: true}, DefaultSandboxLimit, DefaultNameSet, firstName)
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := AssignDisplayIdentity([]DisplayIdentity{first}, map[int]bool{0: true}, DefaultSandboxLimit, DefaultNameSet, firstName)
	if err != nil || second.ColorKey != again.ColorKey {
		t.Fatalf("selection is not stable: %+v %+v %v", second, again, err)
	}
}
