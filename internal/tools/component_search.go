package tools

import (
	"regexp"
	"sort"
	"strings"
)

// Catalog relevance is computed before paging, across the complete registry.
func componentScore(names []string, description, query string) int {
	query = normalizeSearch(query)
	if query == "" {
		return 0
	}
	rank := 5
	for _, name := range names {
		name = normalizeSearch(name)
		switch {
		case name == query:
			return 0
		case strings.HasPrefix(name, query):
			rank = min(rank, 1)
		case containsWord(name, query):
			rank = min(rank, 2)
		case strings.Contains(name, query):
			rank = min(rank, 3)
		}
	}
	if strings.Contains(normalizeSearch(description), query) {
		rank = min(rank, 4)
	}
	return rank
}
func normalizeSearch(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}
func containsWord(value, query string) bool {
	for _, word := range strings.FieldsFunc(value, func(r rune) bool { return r == ' ' || r == '-' || r == '_' || r == '.' }) {
		if word == query {
			return true
		}
	}
	return false
}
func rankedMiseEntries(entries []MiseRegistryEntry, query string) []MiseRegistryEntry {
	result := make([]MiseRegistryEntry, 0, len(entries))
	for _, entry := range entries {
		if componentScore(miseNames(entry), entry.Description, query) < 5 {
			result = append(result, entry)
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		a, b := result[i], result[j]
		ra, rb := componentScore(miseNames(a), a.Description, query), componentScore(miseNames(b), b.Description, query)
		if ra != rb {
			return ra < rb
		}
		if (a.Unavailable == "") != (b.Unavailable == "") {
			return a.Unavailable == ""
		}
		return strings.ToLower(a.ID) < strings.ToLower(b.ID)
	})
	return result
}
func miseNames(entry MiseRegistryEntry) []string {
	names := append([]string{entry.ID}, entry.Aliases...)
	switch entry.ID {
	case "go":
		names = append(names, "golang")
	case "node":
		names = append(names, "Node.js", "nodejs")
	case "python":
		names = append(names, "python3")
	case "gitlab-cli":
		names = append(names, "GitLab CLI", "glab", "gitlab")
	case "github-cli":
		names = append(names, "GitHub CLI", "gh", "github")
	}
	return names
}

var numericSearch = regexp.MustCompile(`^\d+(?:\.\d+)*\.?$`)
var numericParts = regexp.MustCompile(`\d+`)
var versionLetters = regexp.MustCompile(`[a-zA-Z]`)

func normalizeComponentVersionQuery(id, query string, aliases ...string) string {
	query = normalizeSearch(query)
	names := append([]string{id}, aliases...)
	if id == "go" {
		names = append(names, "golang")
	}
	sort.SliceStable(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	for _, name := range names {
		name = normalizeSearch(name)
		if name == "" || !strings.HasPrefix(query, name) {
			continue
		}
		remaining := strings.TrimSpace(strings.TrimPrefix(query, name))
		remaining = strings.TrimSpace(strings.TrimPrefix(remaining, ":"))
		if remaining != "" && (remaining[0] == 'v' || remaining[0] >= '0' && remaining[0] <= '9') {
			query = remaining
			break
		}
	}
	if len(query) > 1 && query[0] == 'v' && query[1] >= '0' && query[1] <= '9' {
		query = query[1:]
	}
	return query
}
func comparableVersion(version string) string {
	value := normalizeSearch(version)
	if len(value) > 1 && value[0] == 'v' && value[1] >= '0' && value[1] <= '9' {
		return value[1:]
	}
	return value
}
func matchesVersion(version, query string) bool {
	version = comparableVersion(version)
	if query == "" {
		return true
	}
	if normalizeSearch(version) == query {
		return true
	}
	if numericSearch.MatchString(query) {
		prefix := query
		if !strings.HasSuffix(prefix, ".") {
			prefix += "."
		}
		return strings.HasPrefix(normalizeSearch(version), prefix)
	}
	return strings.HasPrefix(normalizeSearch(version), query)
}
func versionStable(version string) bool {
	return !versionLetters.MatchString(comparableVersion(version))
}

// Numeric chunks avoid lexical ordering (1.10 is newer than 1.9), without
// rewriting upstream version strings or requiring every provider to use SemVer.
func newerVersion(a, b string) bool {
	pa, pb := numericParts.FindAllString(a, -1), numericParts.FindAllString(b, -1)
	for i := 0; i < max(len(pa), len(pb)); i++ {
		av, bv := "", ""
		if i < len(pa) {
			av = strings.TrimLeft(pa[i], "0")
		}
		if i < len(pb) {
			bv = strings.TrimLeft(pb[i], "0")
		}
		if len(av) != len(bv) {
			return len(av) > len(bv)
		}
		if av != bv {
			return av > bv
		}
	}
	return a < b
}
func rankedVersions(input []MiseVersion, query string) []MiseVersion {
	result := make([]MiseVersion, 0, len(input))
	seen := make(map[string]bool, len(input))
	for _, version := range input {
		if !seen[version.Version] && matchesVersion(version.Version, query) {
			result = append(result, version)
			seen[version.Version] = true
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		a, b := result[i].Version, result[j].Version
		if (comparableVersion(a) == query) != (comparableVersion(b) == query) {
			return comparableVersion(a) == query
		}
		if versionStable(a) != versionStable(b) {
			return versionStable(a)
		}
		return newerVersion(a, b)
	})
	return result
}
func pageItems[T any](items []T, page, perPage int) ([]T, *int) {
	start := min((page-1)*perPage, len(items))
	end := min(start+perPage, len(items))
	result := append([]T{}, items[start:end]...)
	if end < len(items) {
		next := page + 1
		return result, &next
	}
	return result, nil
}
