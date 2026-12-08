package conversation

import (
	"errors"
	"strings"
	"unicode"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// ErrUnsupportedCommand: the message would run a Claude command that
// switches the process to another native session, which this version does
// not follow (history reset: V2).
var ErrUnsupportedCommand = errors.New("the message runs a command that switches the agent's session")

// claudeSessionCommands switch a headless Claude process to another native
// session: /clear with its aliases /reset and /new (claude 2.1.318, a
// non-interactive command; probe clear_command: the process goes on under a
// new session ID). V1 follows one session per participant generation, so it
// would drop the new session's output and wait for the message forever.
// (/resume is an interactive-only command there by the CLI bundle, not
// probed: not refused.)
var claudeSessionCommands = map[string]bool{"clear": true, "reset": true, "new": true}

// commandAdmissible refuses a user's message to a Claude participant whose
// text runs a session-switching command. A peer's message is written
// literally (client_composed) and a Codex input is always literal. The
// match is wider than the CLI's may be (any case, any leading Unicode space
// or BOM): refusing a harmless text is safe, missing a command is not.
func (r *runner) commandAdmissible(to Role, text string) error {
	if a := r.conv.Participant(to); a == nil || a.Spec.Kind != agents.Claude {
		return nil
	}
	// The CLI trims and splits the name at JavaScript's whitespace (\s,
	// which has U+FEFF; unicode.IsSpace adds U+0085).
	space := func(c rune) bool { return unicode.IsSpace(c) || c == '\uFEFF' }
	name, ok := strings.CutPrefix(strings.TrimLeftFunc(text, space), "/")
	if !ok {
		return nil
	}
	if end := strings.IndexFunc(name, space); end >= 0 {
		name = name[:end]
	}
	if claudeSessionCommands[strings.ToLower(name)] {
		return ErrUnsupportedCommand
	}
	return nil
}
