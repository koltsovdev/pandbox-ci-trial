package runtime

import (
	"regexp"
	"sort"
	"strings"
)

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// NormalizeUserEnvironment validates caller-supplied environment entries and
// returns a copy sorted by name. Trusted runtime variables are handled separately.
func NormalizeUserEnvironment(values []string) ([]string, bool) {
	if len(values) > 128 {
		return nil, false
	}
	normalized := append([]string(nil), values...)
	seen := make(map[string]struct{}, len(values))
	total := 0
	for _, entry := range normalized {
		name, value, ok := strings.Cut(entry, "=")
		total += len(entry)
		if !ok || !envNamePattern.MatchString(name) || strings.HasPrefix(name, "PANDBOX_") ||
			strings.ContainsRune(value, 0) || len(entry) > 4096 || total > 64<<10 {
			return nil, false
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, false
		}
		seen[name] = struct{}{}
	}
	sort.Slice(normalized, func(i, j int) bool {
		left, _, _ := strings.Cut(normalized[i], "=")
		right, _, _ := strings.Cut(normalized[j], "=")
		return left < right
	})
	return normalized, true
}
