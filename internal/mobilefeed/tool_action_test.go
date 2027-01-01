package mobilefeed

import (
	"encoding/json"
	"strings"
	"testing"

	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// inShell is a command as Codex reports it: one argument of its own shell.
func inShell(command string) string {
	return "/opt/pandbox/runtime/bin/bash -lc " + `"` + strings.ReplaceAll(command, `"`, `\"`) + `"`
}

// parsed is a list of actions of a type, a command and a path. The name is
// never to be read.
func parsed(t *testing.T, actions ...[3]string) string {
	t.Helper()
	list := []map[string]string{}
	for _, action := range actions {
		list = append(list, map[string]string{"type": action[0], "command": action[1], "name": "/home/private/name", "path": action[2]})
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Unless a group says otherwise, the actions are what Codex 0.180.0 answered.
func TestFeedToolAction(t *testing.T) {
	long := strings.Repeat("a", v.FeedToolActionNameBytes)
	read := func(command, file string) [3]string { return [3]string{"read", command, "/home/private/" + file} }
	for _, test := range []struct {
		command string
		actions [][3]string
		want    string
	}{
		{"cat notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, "notes.txt"},
		{"head -n 5 notes.txt", [][3]string{read("head -n 5 notes.txt", "notes.txt")}, "notes.txt"},
		{"tail -n +2 notes.txt", [][3]string{read("tail -n +2 notes.txt", "notes.txt")}, "notes.txt"},
		{"cat scripts/build", [][3]string{read("cat scripts/build", "scripts/build")}, "build"},
		{"cat /src/build", [][3]string{{"read", "cat /src/build", "/src/build"}}, "build"},
		{"sed -n '1,200p' src/app.go", [][3]string{read("sed -n '1,200p' src/app.go", "app.go")}, "app.go"},
		{`sed -n "1,200p" src/app.go`, [][3]string{read("sed -n '1,200p' src/app.go", "app.go")}, "app.go"},
		{"sed -n 10p src/app.go", [][3]string{read("sed -n 10p src/app.go", "app.go")}, "app.go"},
		{"cat 'a b.txt'", [][3]string{read("cat 'a b.txt'", "a b.txt")}, "a b.txt"},
		{"cd src && cat app.go", [][3]string{read("cat app.go", "app.go")}, "app.go"},
		{"cd src; cat app.go", [][3]string{read("cat app.go", "app.go")}, "app.go"},
		{"cat   notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, "notes.txt"},
		{"cat\tnotes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, "notes.txt"},
		{"  cat notes.txt  ", [][3]string{read("cat notes.txt", "notes.txt")}, "notes.txt"},
		{"cat \"a  b.txt\"", [][3]string{read("cat 'a  b.txt'", "a  b.txt")}, "a b.txt"},
		{"cd  src  &&  cat   app.go", [][3]string{read("cat app.go", "app.go")}, "app.go"},
		{"cd src&&cat app.go", [][3]string{read("cat app.go", "app.go")}, "app.go"},
		{"cd src ;cat app.go", [][3]string{read("cat app.go", "app.go")}, "app.go"},
		{"cd && cat notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, "notes.txt"},
		{"sed  -n  '1,2p'   notes.txt", [][3]string{read("sed -n '1,2p' notes.txt", "notes.txt")}, "notes.txt"},
		{"cat " + long + "b", [][3]string{read("cat "+long+"b", long+"b")}, long},

		// A part of the command is missing from the action.
		{"cat notes.txt | xargs rm", [][3]string{read("cat notes.txt", "notes.txt")}, ""},
		{"cat notes.txt | tee copy.txt", [][3]string{read("cat notes.txt", "notes.txt")}, ""},
		{"cat notes.txt || true", [][3]string{read("cat notes.txt", "notes.txt")}, ""},
		{"echo a.txt | xargs rm && cat notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, ""},
		{"echo a.txt | xargs rm; cat notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, ""},
		{"sort -o out.txt notes.txt && cat out.txt", [][3]string{read("cat out.txt", "out.txt")}, ""},
		{"xargs bash -lc cd src && cat notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, ""},
		{"cd src && xargs rm && cat notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, ""},
		{"cd src || cat notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, ""},
		{"cd src && cd deep && cat notes.txt", [][3]string{read("cat notes.txt", "notes.txt")}, ""},

		// The action covers the command, which may do more than read.
		{"cat notes.txt | sed -n '1w out.txt'", [][3]string{read("cat notes.txt | sed -n '1w out.txt'", "notes.txt")}, ""},
		{"nl notes.txt | sed -n '1e true'", [][3]string{read("nl notes.txt | sed -n '1e true'", "notes.txt")}, ""},
		{"sed -n 1p notes.txt -e '1w out.txt'", [][3]string{read("sed -n 1p notes.txt -e '1w out.txt'", "notes.txt")}, ""},
		{"sed -n -e 1p -e '1w out.txt' notes.txt", [][3]string{read("sed -n -e 1p -e '1w out.txt' notes.txt", "notes.txt")}, ""},
		{"sed -n '1w out.txt' notes.txt", [][3]string{read("sed -n '1w out.txt' notes.txt", "notes.txt")}, ""},
		{"sed -n '1,2p' notes.txt src/app.go", [][3]string{read("sed -n '1,2p' notes.txt src/app.go", "notes.txt")}, ""},
		{"awk 1 notes.txt", [][3]string{read("awk 1 notes.txt", "notes.txt")}, ""},
		{"nl -ba notes.txt", [][3]string{read("nl -ba notes.txt", "notes.txt")}, ""},
		{"nl -l 2 config.go", [][3]string{read("nl -l 2 config.go", "2")}, ""},
		{"less notes.txt", [][3]string{read("less notes.txt", "notes.txt")}, ""},

		// Codex calls these unknown today. Were they a read, the rule would
		// still refuse them.
		{"cat f$(rm x)", [][3]string{read("cat f$(rm x)", "f")}, ""},
		{"cat f`rm x`", [][3]string{read("cat f`rm x`", "f")}, ""},
		{"cat f > out", [][3]string{read("cat f > out", "f")}, ""},
		{"cat <(rm x)", [][3]string{read("cat <(rm x)", "f")}, ""},
		{"cat f; rm x", [][3]string{read("cat f; rm x", "f")}, ""},
		{"cat f & rm x", [][3]string{read("cat f & rm x", "f")}, ""},
		{"cat f\nrm x", [][3]string{read("cat f\nrm x", "f")}, ""},
		{"cdrecord --blank=all && cat app.go", [][3]string{read("cat app.go", "app.go")}, ""},
		{"cd_cleanup --all; cat app.go", [][3]string{read("cat app.go", "app.go")}, ""},
		{"ca t app.go", [][3]string{read("cat app.go", "app.go")}, ""},
		{"xcat app.go", [][3]string{read("cat app.go", "app.go")}, ""},
		{"cat f\nrm x", [][3]string{read("cat f rm x", "x")}, ""},
		{"cd $(rm x) && cat f", [][3]string{read("cat f", "f")}, ""},
		{"sed -n 1p f>out", [][3]string{read("sed -n 1p f>out", "f")}, ""},
		{"sed -n 1p f$(rm)", [][3]string{read("sed -n 1p f$(rm)", "f")}, ""},

		// Other kinds, several actions and none.
		{"find src -name absent -delete", [][3]string{{"search", "find src -name absent -delete", ""}}, ""},
		{"rg -l x | xargs rm", [][3]string{{"search", "rg -l x", ""}}, ""},
		{"ls src", [][3]string{{"listFiles", "ls src", ""}}, ""},
		{"cat x", [][3]string{{"later", "cat x", "x"}}, ""},
		{"bash -lc 'cat notes.txt'", [][3]string{{"unknown", "bash -lc 'cat notes.txt'", ""}}, ""},
		{"cat notes.txt && cat src/app.go", [][3]string{read("cat notes.txt", "notes.txt"), read("cat src/app.go", "app.go")}, ""},
		{"cat /", [][3]string{{"read", "cat /", "/"}}, ""},
		{"cat .", [][3]string{{"read", "cat .", "."}}, ""},
		{"cat no-path", [][3]string{{"read", "cat no-path", ""}}, ""},
		{"true", nil, ""},
	} {
		t.Run(test.command, func(t *testing.T) {
			wantAction(t, map[string]any{"input": inShell(test.command), "command_actions_json": parsed(t, test.actions...)}, test.want)
		})
	}
}

func TestFeedToolActionOfUnreadableData(t *testing.T) {
	action := parsed(t, [3]string{"read", "cat notes.txt", "/home/private/notes.txt"})
	for name, data := range map[string]map[string]any{
		"no actions":        {"input": inShell("cat notes.txt")},
		"shortened actions": {"input": inShell("cat notes.txt"), "command_actions_json": action[:len(action)-5]},
		"not a list":        {"input": inShell("cat notes.txt"), "command_actions_json": `{"type":"read"}`},
		"null":              {"input": inShell("cat notes.txt"), "command_actions_json": `null`},
		"path is a number":  {"input": inShell("cat notes.txt"), "command_actions_json": `[{"type":"read","command":"cat notes.txt","path":5}]`},
		"path is null":      {"input": inShell("cat notes.txt"), "command_actions_json": `[{"type":"read","command":"cat notes.txt","path":null}]`},
		"no input":          {"command_actions_json": action},
		"no shell":          {"input": "cat notes.txt", "command_actions_json": action},
		"shortened input":   {"input": inShell("cat notes.txt")[:40], "command_actions_json": action},
	} {
		t.Run(name, func(t *testing.T) { wantAction(t, data, "") })
	}
}

// wantAction reads the row with both events of the call, and with its end
// alone: Codex repeats the command and its actions there.
func wantAction(t *testing.T, data map[string]any, want string) {
	t.Helper()
	var j journal
	for _, phase := range []string{"started", "completed"} {
		event := j.tool("A", phase)
		event.Data["name"] = "shell"
		for key, value := range data {
			event.Data[key] = value
		}
	}
	for _, floor := range []uint64{0, 1} {
		j.floor = floor
		page := j.answer(t, Query{}).(v.FeedPage)
		if len(page.Items) != 1 {
			t.Fatalf("items: %+v", page.Items)
		}
		action := page.Items[0].Data.(v.FeedToolData).Action
		if want == "" && action != nil || want != "" && (action == nil || *action != v.FeedToolAction{Kind: "read", Name: want}) {
			t.Fatalf("after %d: action %+v, want %q", floor, action, want)
		}
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "/home/private") {
			t.Fatalf("the answer has the whole path: %s", raw)
		}
	}
}
