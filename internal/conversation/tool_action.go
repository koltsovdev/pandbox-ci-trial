package conversation

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

// ToolAction is the one thing a command does: the file it reads.
type ToolAction struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

const (
	// ToolActionRead is the only kind so far.
	ToolActionRead = "read"
	// ToolActionNameBytes bounds the name of a file.
	ToolActionNameBytes = 200
)

var (
	// plainRead is a command that can do nothing but read: nothing in it
	// starts another command or redirects, and of sed only the printing of
	// lines by number from one file, because its scripts can also write files
	// and start programs. (\x60 is a backquote.)
	plainRead = regexp.MustCompile(`^((cat|head|tail) [^|;&<>$\x60\n]+|sed -n '?\d+(,\d+)?p'? [^- |;&<>$\x60\n][^ |;&<>$\x60\n]*)$`)
	// onlyCD is what may stand before it, in plain words.
	onlyCD = regexp.MustCompile(`^(cd( [^|;&<>$\x60\n]*)?(&&|;) ?)?$`)
	quotes = strings.NewReplacer(`'`, "", `"`, "", `\`, "")
	spaces = regexp.MustCompile(`[ \t]+`)
)

// plainWords removes what Codex may write differently in the two texts of a
// command: quotes, and how many spaces part its words. A new line stays, as it
// ends a command.
func plainWords(command string) string {
	return strings.Trim(spaces.ReplaceAllString(quotes.Replace(command), " "), " ")
}

// ToolAction is the file a Codex command reads, as Codex parsed its own
// command. Codex leaves out parts of a command it takes for unimportant, also
// ones that change files (echo x | xargs rm && cat f is a read of f), so the
// action has to cover all that its shell was given. A wrong label is worse
// than none: a command that gets one leaves plainRead. The name comes from the
// path: Codex's own name skips folders like build, so that of scripts/build is
// scripts, and may be the whole path.
func (e Event) ToolAction() *ToolAction {
	parsed, _ := e.Data["command_actions_json"].(string)
	input, _ := e.Data["input"].(string)
	var actions []struct{ Type, Command, Path string }
	if json.Unmarshal([]byte(parsed), &actions) != nil || len(actions) != 1 {
		return nil
	}
	action := actions[0]
	_, script, _ := strings.Cut(plainWords(input), "-lc ")
	before, covered := strings.CutSuffix(script, plainWords(action.Command))
	name := oneLine(path.Base(action.Path), ToolActionNameBytes)
	if action.Type != ToolActionRead || name == "" || name == "." || name == "/" || !covered || !onlyCD.MatchString(before) || !plainRead.MatchString(action.Command) {
		return nil
	}
	return &ToolAction{Kind: ToolActionRead, Name: name}
}
