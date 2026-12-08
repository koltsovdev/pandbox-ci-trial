package sessionrecap

import (
	"encoding/json"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/recap"
)

func TestSharedPromptEvidenceForSoloAndPair(t *testing.T) {
	native := func() *recap.NativeWindow {
		first := recap.NativeMessage{Role: "User", Text: "Fix login", Marker: "input", Time: "2026-11-22T19:39:09.407Z"}
		return &recap.NativeWindow{First: first, Recent: []recap.NativeMessage{first, {Role: "Assistant", Text: "Login fixed", Time: "2026-11-22T19:39:09.465Z"}},
			State: "idle", StartSeen: true, EndSeen: true, Completed: []string{"turn"},
			Boundary: "complete:turn", LastInput: "input", LastEvent: "2026-11-22T19:39:09.465Z"}
	}
	codex := recap.Source{ThreadID: "codex-thread", Native: native()}
	claude := recap.Source{ThreadID: "claude:thread", Native: native()}
	a, aOK := compileEvidence([]recap.Source{codex}, nil)
	b, bOK := compileEvidence([]recap.Source{claude}, nil)
	if !aOK || !bOK || a.History != b.History || a.History != "User: Fix login\n\nAssistant: Login fixed" || a.Revision == b.Revision {
		t.Fatalf("shared evidence or native identity lost: %+v %+v", a, b)
	}
	room := &recap.ConversationSource{ID: "pair", Primary: recap.AgentSource{Kind: "codex", Thread: "codex-thread", Generation: 1},
		Peer: recap.AgentSource{Kind: "claude", Thread: "thread", Generation: 1}}
	sources := []recap.Source{codex, claude}
	pair, ok := compileEvidence(sources, room)
	if !ok || !strings.Contains(pair.History, "Peer:") || pair.Completed != 1 || pair.Busy {
		t.Fatalf("bad pair evidence: %+v", pair)
	}
	claude.Native.Boundary = "complete:new-peer-turn"
	after, ok := compileEvidence(sources, room)
	if !ok || pair.Revision == after.Revision || pair.History != after.History {
		t.Fatal("peer boundary must invalidate pending inference even with the same display text")
	}
	room.Peer.Generation++
	generation, ok := compileEvidence(sources, room)
	if !ok || generation.Revision == after.Revision {
		t.Fatal("peer generation is part of the source identity")
	}
	claude.Native.State = "unknown"
	if _, ok := compileEvidence(sources, room); ok {
		t.Fatal("unconfirmed peer must preserve the previous recap")
	}
}

func TestPromptFitsSharedEstimatedAndUTF8ByteBudgets(t *testing.T) {
	for _, sample := range []struct{ name, text string }{
		{"English", "Confirm that retrying a timed out database transaction does not produce a duplicate charge. "},
		{"Russian", "Проверь, что повтор запроса после сбоя не отправляет одно и то же сообщение. "},
		{"CJK", "確認重試逾時的交易時不會多收款項。支払いの記録を確認してください。"},
		{"code", "func(x *T) error { if x == nil { return errors.New(\"missing\") }; return x.check() }\n"},
	} {
		t.Run(sample.name, func(t *testing.T) {
			first := recap.NativeMessage{Role: "User", Text: "FIRST " + strings.Repeat(sample.text, 30), Marker: "first"}
			windows := []*recap.NativeWindow{{First: first}, {}}
			for i := range 30 {
				role := "User"
				if i%2 == 1 {
					role = "Assistant"
				}
				message := recap.NativeMessage{Role: role, Text: "message-" + strconv.Itoa(i) + " " + strings.Repeat(sample.text, 45),
					Marker: strconv.Itoa(i), Time: strconv.Itoa(i + 10)}
				// Interleave both participants among the newest turns.
				windows[i%4/2].Recent = append(windows[i%4/2].Recent, message)
			}
			history := promptEvidence(windows)
			if !utf8.ValidString(history) || len(history) > evidenceBytes || estimatedUnits(history) > evidenceTokens*4 {
				t.Fatalf("budget overflow: %d bytes, %d estimated tokens", len(history), estimatedUnits(history)/4)
			}
			for _, want := range []string{"FIRST", "Primary:", "Peer:", "message-29", "message-14"} {
				if !strings.Contains(history, want) {
					t.Fatalf("budget dropped %q", want)
				}
			}
			if strings.Contains(history, "message-13 ") {
				t.Fatal("included a message outside the last 16")
			}
			previous := recap.Normalize(strings.Repeat(sample.text, 10))
			payload, _ := json.Marshal(map[string]string{"history": history, "previous": previous})
			prompt, err := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e",
				editorialScript+"\nprocess.stdout.write(recapPrompt(JSON.parse(process.argv[1])));", string(payload)).Output()
			if err != nil || len(prompt) > 10*1024 || estimatedUnits(string(prompt)) > 3300*4 {
				t.Fatalf("constructed prompt: %d bytes, %d estimated tokens, error=%v", len(prompt), estimatedUnits(string(prompt))/4, err)
			}
		})
	}
}
