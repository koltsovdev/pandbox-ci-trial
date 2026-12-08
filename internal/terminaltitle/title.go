// Package terminaltitle owns the public Tab-title contract shared by Sandbox
// creation, opening an additional Tab, and rename.
package terminaltitle

import (
	"strings"
	"unicode/utf8"
)

const MaxRunes = 80

func Normalize(value string) (string, bool) {
	value = strings.TrimSpace(value)
	return value, value != "" && utf8.RuneCountInString(value) <= MaxRunes
}
