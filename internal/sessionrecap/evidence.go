package sessionrecap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/recap"
)

const (
	recentMessageLimit = 16
	evidenceTokens     = 2300 // Estimated. Leave room for instructions and the previous recap.
	evidenceBytes      = 7 << 10
	messageTokens      = 450
	messageBytes       = 1600
)

// Estimate token pressure without a provider-specific tokenizer. ASCII
// punctuation and non-ASCII text are charged more than ordinary prose.
func estimatedUnits(text string) int {
	total := 0
	for _, r := range text {
		total += runeUnits(r)
	}
	return total
}

func runeUnits(r rune) int {
	switch {
	case r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' '):
		return 1
	case r > 0xFFFF:
		return 12
	case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hangul, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
		return 8
	default:
		return 4
	}
}

func trimEvidence(text string, units, maxBytes int) string {
	text = strings.TrimSpace(text)
	for i, r := range text {
		units -= runeUnits(r)
		if units < 0 || i+utf8.RuneLen(r) > maxBytes {
			return strings.TrimSpace(text[:i])
		}
	}
	return text
}

type evidenceMessage struct {
	recap.NativeMessage
	participant int
}

func promptEvidence(windows []*recap.NativeWindow) string {
	var recent []evidenceMessage
	first := windows[0].First
	for participant, window := range windows {
		for _, m := range window.Recent {
			if (m.Role == "User" || m.Role == "Assistant") && m.Text != "" {
				recent = append(recent, evidenceMessage{m, participant})
			}
		}
	}
	if len(windows) > 1 {
		sort.SliceStable(recent, func(i, j int) bool { return recent[i].Time < recent[j].Time })
	}
	if len(recent) > recentMessageLimit {
		recent = recent[len(recent)-recentMessageLimit:]
	}
	var lines []string
	units, bytes := evidenceTokens*4, evidenceBytes
	paired := len(windows) > 1
	if paired {
		const longestHeading = "Primary:\n"
		units -= estimatedUnits(longestHeading) * (len(recent) + 1)
		bytes -= len(longestHeading) * (len(recent) + 1)
	}
	// Reserve a slice for the first request and small slices for every recent
	// message. The newest messages get first use of the remaining budget.
	initial := trimEvidence(first.Text, 160*4, 620)
	if initial != "" {
		line := "User: " + initial
		if paired {
			line = "Primary:\n" + line
		}
		lines = append(lines, line)
		units -= estimatedUnits("User: " + initial + "\n\n")
		bytes -= len("User: " + initial + "\n\n")
	}
	cropped := make([]string, len(recent))
	for i := len(recent) - 1; i >= 0; i-- {
		m := recent[i]
		if m.participant == 0 && m.Marker == first.Marker {
			continue
		}
		label := m.Role + ": "
		overhead := label + "\n\n"
		text := trimEvidence(m.Text, min(messageTokens*4, units-estimatedUnits(overhead)-i*60*4), min(messageBytes, bytes-len(overhead)-i*150))
		if text != "" {
			cropped[i] = label + text
			units -= estimatedUnits(overhead + text)
			bytes -= len(overhead + text)
		}
	}
	participant := 0
	for i, line := range cropped {
		if line == "" {
			continue
		}
		if next := recent[i].participant; paired && next != participant {
			line = [2]string{"Primary:\n", "Peer:\n"}[next] + line
			participant = next
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n\n")
}

type evidenceBoundary struct {
	Thread, LastInput, Boundary, LastEvent, State string
	StartSeen, EndSeen                            bool
}

func compileEvidence(sources []recap.Source, room *recap.ConversationSource) (recap.Source, bool) {
	primary := sources[0]
	var windows []*recap.NativeWindow
	var boundaries []evidenceBoundary
	for _, source := range sources {
		window := source.Native
		if window == nil || !window.StartSeen || (window.State != "busy" && (window.State != "idle" || !window.EndSeen)) {
			return recap.Source{}, false
		}
		eventTime, err := time.Parse(time.RFC3339Nano, window.LastEvent)
		if err != nil {
			return recap.Source{}, false
		}
		if eventTime.After(primary.LastEvent) {
			primary.LastEvent = eventTime
		}
		primary.Busy = primary.Busy || window.State == "busy"
		windows = append(windows, window)
		boundaries = append(boundaries, evidenceBoundary{source.ThreadID, window.LastInput, window.Boundary,
			window.LastEvent, window.State, window.StartSeen, window.EndSeen})
	}
	primary.History = promptEvidence(windows)
	if primary.History == "" {
		return recap.Source{}, false
	}
	primary.Completed = len(primary.Native.Completed)
	input, _ := json.Marshal(struct {
		Room       *recap.ConversationSource
		Boundaries []evidenceBoundary
		History    string
	}{room, boundaries, primary.History})
	revision := sha256.Sum256(input)
	primary.Revision = "v2:" + hex.EncodeToString(revision[:])
	return primary, true
}
