package terminaltitle

import (
	"strings"
	"testing"
)

func TestNormalizeUnicodeBoundary(t *testing.T) {
	for _, unit := range []string{"a", "я", "界", "🚀"} {
		if value, ok := Normalize("  " + strings.Repeat(unit, 80) + "  "); !ok || value != strings.Repeat(unit, 80) {
			t.Fatalf("80 %q runes rejected: %q %v", unit, value, ok)
		}
		if _, ok := Normalize(strings.Repeat(unit, 81)); ok {
			t.Fatalf("81 %q runes accepted", unit)
		}
	}
}
