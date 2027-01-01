package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/koltsovdev/pandbox/internal/agents"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type chatFileReaderFunc func(context.Context, string, string, string, string, int64) ([]byte, error)

func (f chatFileReaderFunc) ReadWorkspaceFile(ctx context.Context, owner, sessionID, incarnation, relative string, limit int64) ([]byte, error) {
	return f(ctx, owner, sessionID, incarnation, relative, limit)
}

func (f chatFileReaderFunc) UploadFile(context.Context, string, string, string, []byte) (string, error) {
	return "", errors.New("unexpected copy of a workspace file")
}

func (f chatFileReaderFunc) ReadFile(context.Context, string, string, string) ([]byte, error) {
	return nil, errors.New("unexpected read of a copy")
}

func TestSoloOnARuntimeWithoutChatFilesKeepsTheOrdinaryStart(t *testing.T) {
	for _, kind := range []string{agents.Codex, agents.Claude} {
		t.Run(kind, func(t *testing.T) {
			executions := newFakeExecutions()
			executions.without = map[string]bool{"workspace": true}
			s := NewService(nil, nil, executions, nil)
			defer s.cancel()
			s.chatFiles = chatFileReaderFunc(func(context.Context, string, string, string, string, int64) ([]byte, error) {
				t.Fatal("the start read a workspace file")
				return nil, nil
			})
			conv := Conversation{ID: "ordinary", OwnerID: "owner", SessionID: "workspace", Status: StatusActive,
				Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: kind}}}}
			r := newRunner(s, conv)
			defer r.cancel()
			r.nextGeneration(Primary, "key", false)
			a := r.conv.Participant(Primary)
			tools := r.startTools(Primary)
			if tools != (processTools{}) || startInstructions(a, nil, tools) != "" || argValue(a.StartArgv, "--mcp-config") != "" {
				t.Fatalf("ordinary Solo gained integration options: tools=%+v argv=%v", tools, a.StartArgv)
			}
			exec, err := r.createExecution(Primary)
			if err != nil || exec.PeerKey != "" {
				t.Fatalf("ordinary Solo got a peer channel: key=%q err=%v", exec.PeerKey, err)
			}
		})
	}
}

func TestSoloChatFileToolsFreezeStartAndReplay(t *testing.T) {
	for _, kind := range []string{agents.Codex, agents.Claude} {
		t.Run(kind, func(t *testing.T) {
			const key = "abc123"
			executions := newFakeExecutions()
			s := NewService(nil, nil, executions, nil)
			defer s.cancel()
			s.chatFiles = chatFileReaderFunc(func(context.Context, string, string, string, string, int64) ([]byte, error) {
				return nil, nil
			})
			conv := Conversation{ID: "chat", OwnerID: "owner", SessionID: "workspace", Status: StatusActive,
				Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: kind}}}}
			r := newRunner(s, conv)
			defer r.cancel()
			r.nextGeneration(Primary, key, false)
			a := r.conv.Participant(Primary)
			a.PendingStart = pendingStart(a, nil, "probe", false, *a.StartTools)
			if *a.StartTools != (processTools{ChatFiles: true}) || r.chatFileTools(Peer) {
				t.Fatalf("groups = %+v", a.StartTools)
			}
			first, err := r.createExecution(Primary)
			if err != nil || first.PeerKey != key {
				t.Fatalf("start = %+v, %v", first, err)
			}
			assertFileGroup := func(participant *Participant, tools processTools) {
				t.Helper()
				var config []byte
				if kind == agents.Claude {
					config = []byte(argValue(participant.StartArgv, "--mcp-config"))
				} else {
					config, _ = json.Marshal(codexThreadParams(participant, nil, key, tools))
				}
				if !strings.Contains(string(config), `"PANDBOX_PEER_TOOLS":"chat_files"`) {
					t.Fatalf("Solo with Messenger Off argv/thread = %s", config)
				}
			}
			assertFileGroup(a, r.startTools(Primary))

			raw, err := bson.Marshal(r.conv)
			if err != nil {
				t.Fatal(err)
			}
			var saved Conversation
			if err := bson.Unmarshal(raw, &saved); err != nil {
				t.Fatal(err)
			}
			// The generation must replay its saved key and tools even while an
			// old runtime or a rolling Manager makes the capability unavailable.
			executions.without = map[string]bool{conv.SessionID: true}
			replay := newRunner(s, saved)
			defer replay.cancel()
			replayed, err := replay.createExecution(Primary)
			if err != nil || replayed.ID != first.ID || replayed.PeerKey != first.PeerKey {
				t.Fatalf("replay = %+v, %v", replayed, err)
			}
			assertFileGroup(saved.Participant(Primary), replay.startTools(Primary))
			replay.nextGeneration(Primary, "next", false)
			if next := replay.startTools(Primary); next != (processTools{}) {
				t.Fatalf("unsupported runtime got tools %+v", next)
			}
			// Legacy pending starts have no frozen tool field. Their saved
			// instruction presence still distinguishes the two Solo cases.
			legacy := replay.conv.Participant(Primary)
			legacy.StartTools = nil
			for _, messenger := range []bool{false, true} {
				legacy.PendingStart = pendingStart(legacy, nil, "old", false, processTools{Messenger: messenger})
				if got := replay.startTools(Primary); got != (processTools{Messenger: messenger}) {
					t.Fatalf("legacy messenger=%v, replay tools=%+v", messenger, got)
				}
			}
		})
	}
}

// Both providers are told to send a page as one file, only with the file
// tool, and the longest instructions still fit in an argument of a process.
func TestChatFileInstructionsAskForOneFilePages(t *testing.T) {
	const rule = "Send an HTML page as one file: keep its styles, scripts, images, fonts and data inside it, and load nothing from the internet.\n"
	all := processTools{Messenger: true, ChatFiles: true, Questions: true, Merges: true}
	without := all
	without.ChatFiles = false
	for _, kind := range []string{agents.Codex, agents.Claude} {
		self := &Participant{Role: Primary, Spec: AgentSpec{Kind: kind}}
		told := func(tools processTools) string {
			if kind == agents.Claude {
				return argValue(claudeArgv(self, nil, "key", false, tools), "--append-system-prompt")
			}
			text, _ := codexThreadParams(self, nil, "key", tools)["developerInstructions"].(string)
			return text
		}
		if !strings.Contains(told(processTools{ChatFiles: true}), rule) || !strings.Contains(told(all), rule) {
			t.Fatalf("%s is not told how to send a page", kind)
		}
		if strings.Contains(told(without), "HTML") {
			t.Fatalf("%s without the file tool is told about pages", kind)
		}
		partner := &Participant{Role: Peer, Spec: AgentSpec{Kind: agents.Codex}}
		if size := len(startInstructions(self, partner, all)); size > 16<<10 {
			t.Fatalf("%s instructions take %d bytes", kind, size)
		} else {
			t.Logf("%s instructions take %d bytes", kind, size)
		}
	}
}

func TestTransientRuntimeFailureKeepsTheChatFileTool(t *testing.T) {
	executions := newFakeExecutions()
	s := NewService(nil, nil, executions, nil)
	defer s.cancel()
	s.SetChatFileExports(chatFileReaderFunc(func(context.Context, string, string, string, string, int64) ([]byte, error) {
		return nil, nil
	}), nil)
	r := newRunner(s, Conversation{ID: "room", OwnerID: "owner", SessionID: "workspace", Status: StatusActive,
		Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: agents.Claude}}}})
	defer r.cancel()
	executions.capabilityErrs = 1
	r.nextGeneration(Primary, "key", false)
	if tools := r.startTools(Primary); tools != (processTools{ChatFiles: true}) {
		t.Fatalf("tools after a transient failure = %+v", tools)
	}
	executions.without = map[string]bool{"workspace": true}
	r.nextGeneration(Primary, "next", false)
	if tools := r.startTools(Primary); tools != (processTools{}) {
		t.Fatalf("tools on a runtime without the capability = %+v", tools)
	}
}

func TestChatFileToolsDoNotExposeInputInToolCards(t *testing.T) {
	input := json.RawMessage(`{"path":"private/plans.txt"}`)
	for _, phase := range []string{"started", "completed"} {
		tool := codexTool(codexItem{Type: "mcpToolCall", ID: "export", Server: codexPeerServer, Tool: chatFileTool, Arguments: input}, phase)
		if tool == nil || tool.Input != "" {
			t.Fatalf("Codex %s retained file arguments: %+v", phase, tool)
		}
	}
	tool := claudeToolStart(claudeBlock{ID: "export", Name: "mcp__" + peerServerName + "__" + chatFileTool, Input: input}, nil)
	if tool.Input != "" || tool.Extra["arguments_json"] != "" {
		t.Fatalf("Claude retained file arguments: %+v", tool)
	}
}

func TestChatFileDigestChecksTheBytesReadAndProviderLimit(t *testing.T) {
	s := NewService(nil, nil, nil, nil)
	defer s.cancel()
	s.chatFiles = chatFileReaderFunc(func(_ context.Context, owner, workspace, incarnation, relative string, limit int64) ([]byte, error) {
		if owner != "owner" || workspace != "workspace" || incarnation != "inc" || relative != "repo/report.txt" || limit != 3 {
			t.Fatalf("scoped read called with %q %q %q %q %d", owner, workspace, incarnation, relative, limit)
		}
		return []byte("abc"), nil
	})
	source := chatFileSource{ownerID: "owner", sessionID: "workspace", incarnation: "inc", relative: "repo/report.txt"}
	got, err := s.checkChatFile(context.Background(), source, 3)
	if err != nil || string(got.data) != "abc" || got.name != "report.txt" ||
		got.sha256 != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("checked bytes = %+v, %v", got, err)
	}
	for i := 0; i < chatFileReadSlots; i++ {
		s.chatFileSlots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.checkChatFile(ctx, source, 3); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("full read capacity = %v", err)
	}
	<-s.chatFileSlots
	if _, err := s.checkChatFile(t.Context(), source, 3); err != nil {
		t.Fatalf("read after a slot was released: %v", err)
	}
}

func TestChatFileAuthorityRejectsOldPeerOrClosingProcess(t *testing.T) {
	s := NewService(nil, nil, nil, nil)
	defer s.cancel()
	p := Participant{Role: Primary, Generation: 4, ExecutionID: "execution", StartTools: &processTools{ChatFiles: true}}
	r := newRunner(s, Conversation{Status: StatusActive, Participants: []Participant{p, {Role: Peer}}})
	defer r.cancel()
	r.live[Primary.index()] = newLiveAgent(p.Generation)

	if !r.chatFileAuthority(Primary, 4, "execution") {
		t.Fatal("live primary was refused")
	}
	if r.chatFileAuthority(Primary, 3, "execution") || r.chatFileAuthority(Primary, 4, "other") ||
		r.chatFileAuthority(Peer, 4, "execution") {
		t.Fatal("old generation, wrong execution or peer passed authorization")
	}
	r.conv.StopStatus = StatusStopped
	if r.chatFileAuthority(Primary, 4, "execution") {
		t.Fatal("the primary became ineligible while the file was being read")
	}
}

func TestChatFileAppliesTheProviderLimitAndTenMiBCeiling(t *testing.T) {
	for _, tc := range []struct {
		provider, limit int64
	}{
		{0, session.MaxUploadBytes},
		{4096, 4096},
		{session.MaxUploadBytes, session.MaxUploadBytes},
		{session.MaxUploadBytes + 1, session.MaxUploadBytes},
		{100 << 20, session.MaxUploadBytes},
	} {
		t.Run(fmt.Sprint(tc.provider), func(t *testing.T) {
			s := NewService(nil, nil, nil, nil)
			defer s.cancel()
			var size = tc.limit
			s.chatFiles = chatFileReaderFunc(func(_ context.Context, _, _, _, _ string, limit int64) ([]byte, error) {
				if limit != tc.limit {
					t.Fatalf("workspace read limit = %d, want %d", limit, tc.limit)
				}
				return make([]byte, size), nil
			})
			source := chatFileSource{relative: "file"}
			checked, err := s.checkChatFile(t.Context(), source, tc.provider)
			if err != nil || int64(len(checked.data)) != tc.limit {
				t.Fatalf("file at limit: length=%d, error=%v", len(checked.data), err)
			}
			size++
			if _, err := s.checkChatFile(t.Context(), source, tc.provider); !errors.Is(err, appRuntime.ErrFileTooLarge) ||
				chatFileRefusal(err).Code != "file_too_large" {
				t.Fatalf("file over limit: error=%v, code=%s", err, chatFileRefusal(err).Code)
			}
		})
	}
}
