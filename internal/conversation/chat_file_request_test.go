package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestChatFileRequestIsDurableAndPrivate(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reads atomic.Int32
				h := chatFileHarness(t, provider, func(context.Context, string, string) (FileExportRef, int64, error) {
					return FileExportRef{Provider: "mattermost", Instance: "private-instance", ChannelID: "private-channel", LinkGeneration: "private-link"}, 4, nil
				}, func(_ context.Context, owner, sandbox, incarnation, relative string, limit int64) ([]byte, error) {
					reads.Add(1)
					if owner != "owner" || sandbox == "" || incarnation != "runtime-incarnation" || relative != "private/report.txt" || limit != 4 {
						return nil, errors.New("unexpected scope")
					}
					return []byte("data"), nil
				})
				id := h.executionOf(Primary)
				h.executions.push(id, "stdout", "unrelated text private/report.txt\n{")
				h.eventually("partial output holds the cursor", func() bool {
					var partial bool
					h.onRunner(func(r *runner) { partial = len(r.liveOf(Primary).line) > 0 })
					return partial
				})
				if events := h.eventsOf(EventAgentFileExport); len(events) != 0 {
					t.Fatalf("ordinary text created an export: %+v", events)
				}
				h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostAcks = 1 })
				emitChatFileRequest(h, id, "request", map[string]any{"path": "private/report.txt"})
				decision := chatFileReply(h, id, "request")
				if !decision.OK || decision.MessageID == "" {
					t.Fatalf("admission = %+v", decision)
				}
				emitChatFileRequest(h, id, "request", map[string]any{"path": "private/report.txt"})
				h.eventually("replayed saved decision", func() bool {
					return len(h.executions.process(id).replied) == 2
				})
				events := h.eventsOf(EventAgentFileExport)
				if len(events) != 1 || reads.Load() != 1 {
					t.Fatalf("replay exported %d times and read %d times", len(events), reads.Load())
				}
				event := events[0]
				if event.FileExport == nil || event.FileExport.RelativePath != "private/report.txt" ||
					event.Data["export_id"] != decision.MessageID || event.Data["name"] != "report.txt" {
					t.Fatalf("export metadata and source = %+v", event)
				}
				wire, err := json.Marshal(event.ShortView())
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{"private/", "private-channel", "private-instance", "private-link", "runtime-incarnation", event.FileExport.SHA256} {
					if strings.Contains(string(wire), secret) {
						t.Fatalf("private reference reached wire: %s", wire)
					}
				}
			})
		})
	}
}

func TestChatFileRequestRefusesUnprovenTargetAndArguments(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		err        error
		fields     map[string]any
	}{
		{"lookup failed", "export_unavailable", errors.New("link store is unavailable"), map[string]any{"path": "report"}},
		{"incomplete destination", "export_unavailable", nil, map[string]any{"path": "report"}},
		{"ambiguous", "chat_ambiguous", ErrAmbiguousChatFileTarget, map[string]any{"path": "report"}},
		{"wrong session", "invalid_path", nil, map[string]any{"path": "report", "session_id": "other"}},
		{"escape", "invalid_path", nil, map[string]any{"path": "../report"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := chatFileHarness(t, "claude", func(context.Context, string, string) (FileExportRef, int64, error) {
				return FileExportRef{}, 0, tc.err
			}, func(context.Context, string, string, string, string, int64) ([]byte, error) {
				t.Error("refused request reached the runtime")
				return nil, nil
			})
			id := h.executionOf(Primary)
			emitChatFileRequest(h, id, "refused", tc.fields)
			if result := chatFileReply(h, id, "refused"); result.OK || result.Code != tc.code {
				t.Fatalf("refusal = %+v", result)
			}
			if got := h.eventsOf(EventAgentFileExport); len(got) != 0 {
				t.Fatalf("refused event = %+v", got)
			}
		})
	}
}

// chatFileWorkspace is one sandbox with one source file and saved copies.
type chatFileWorkspace struct {
	mu          sync.Mutex
	incarnation string
	source      string
	copies      map[string]string // by "owner/sandbox/name"
	saveErr     error
}

func (w *chatFileWorkspace) edit(change func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	change()
}

func (w *chatFileWorkspace) ReadWorkspaceFile(_ context.Context, _, _, incarnation, _ string, _ int64) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if incarnation != w.incarnation {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	return []byte(w.source), nil
}

func (w *chatFileWorkspace) UploadFile(_ context.Context, ownerID, sessionID, name string, content []byte) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.saveErr != nil {
		return "", w.saveErr
	}
	w.copies[ownerID+"/"+sessionID+"/"+name] = string(content)
	return name, nil
}

func (w *chatFileWorkspace) ReadFile(_ context.Context, ownerID, sessionID, name string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	content, ok := w.copies[ownerID+"/"+sessionID+"/"+name]
	if !ok {
		return nil, fmt.Errorf("read sandbox file: %w", appRuntime.ErrFileNotFound)
	}
	return []byte(content), nil
}

func chatFileWorkspaceHarness(t *testing.T, ref FileExportRef, resolveErr error) (*harness, *chatFileWorkspace) {
	t.Helper()
	resolve := func(context.Context, string, string) (FileExportRef, int64, error) { return ref, 0, resolveErr }
	h := chatFileHarness(t, "claude", resolve, nil)
	files := &chatFileWorkspace{incarnation: "runtime-incarnation", source: "first", copies: map[string]string{}}
	h.service.SetChatFileExports(files, resolve)
	return h, files
}

func TestChatFileExportImageDimensions(t *testing.T) {
	png := questionPNG(t)
	for _, tc := range []struct {
		name    string
		content string
		image   bool
	}{
		{"shot.png", string(png), true},
		{"notes.txt", "notes", false},
		{"broken.png", string(png[:len(png)-1]), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, files := chatFileWorkspaceHarness(t, FileExportRef{}, ErrNoChatFileTarget)
			files.edit(func() { files.source = tc.content })
			id := h.executionOf(Primary)
			emitChatFileRequest(h, id, "export", map[string]any{"path": "repo/" + tc.name})
			if result := chatFileReply(h, id, "export"); !result.OK {
				t.Fatalf("export refused: %+v", result)
			}
			events := h.eventsOf(EventAgentFileExport)
			if len(events) != 1 {
				t.Fatalf("exports = %+v", events)
			}
			width, hasWidth := events[0].Data["width"]
			height, hasHeight := events[0].Data["height"]
			if hasWidth != tc.image || hasHeight != tc.image || tc.image && (width != 4 || height != 3) {
				t.Fatalf("export metadata = %+v", events[0].Data)
			}
			name, data, err := h.service.HistoryFile(t.Context(), "owner", h.pair.ID, events[0].Seq)
			if err != nil || name != tc.name || string(data) != tc.content {
				t.Fatalf("download = %q, %d bytes, %v", name, len(data), err)
			}
		})
	}
}

func TestChatFileWithoutAChatIsKeptForTheWebConversation(t *testing.T) {
	h, files := chatFileWorkspaceHarness(t, FileExportRef{}, ErrNoChatFileTarget)
	id := h.executionOf(Primary)
	emitChatFileRequest(h, id, "web", map[string]any{"path": "repo/shot.png"})
	if result := chatFileReply(h, id, "web"); !result.OK || result.MessageID == "" || result.Message != webOnlyExportNotice {
		t.Fatalf("admission without a chat = %+v", result)
	}
	events := h.eventsOf(EventAgentFileExport)
	if len(events) != 1 || events[0].FileExport == nil || !events[0].FileExport.WebOnly() {
		t.Fatalf("web export = %+v", events)
	}
	download := func() (string, string, error) {
		name, data, err := h.service.HistoryFile(t.Context(), "owner", h.pair.ID, events[0].Seq)
		return name, string(data), err
	}
	for _, step := range []struct {
		name   string
		change func()
	}{
		{"unchanged", func() {}},
		{"source overwritten", func() { files.source = "later" }},
		{"runtime restarted", func() { files.incarnation = "next-incarnation" }},
	} {
		files.edit(step.change)
		if name, data, err := download(); err != nil || name != "shot.png" || data != "first" {
			t.Fatalf("%s: history file = %q, %q, %v", step.name, name, data, err)
		}
	}
	files.edit(func() {
		for name := range files.copies {
			files.copies[name] = "other"
		}
	})
	if _, data, err := download(); !errors.Is(err, ErrNotFound) || data != "" {
		t.Fatalf("changed copy = %q, %v", data, err)
	}
	files.edit(func() { clear(files.copies) })
	if _, data, err := download(); !errors.Is(err, ErrNotFound) || data != "" {
		t.Fatalf("missing copy = %q, %v", data, err)
	}
}

func TestChatFileWithoutASavedCopyIsRefused(t *testing.T) {
	h, files := chatFileWorkspaceHarness(t, FileExportRef{}, ErrNoChatFileTarget)
	files.edit(func() { files.saveErr = errors.New("no space left") })
	id := h.executionOf(Primary)
	emitChatFileRequest(h, id, "full", map[string]any{"path": "report"})
	if result := chatFileReply(h, id, "full"); result.OK || result.Code != "export_unavailable" {
		t.Fatalf("admission without a copy = %+v", result)
	}
	if events := h.eventsOf(EventAgentFileExport); len(events) != 0 {
		t.Fatalf("an export without a copy was published: %+v", events)
	}
}

func TestChatFileForAConnectedChatIsNotCopied(t *testing.T) {
	h, files := chatFileWorkspaceHarness(t, FileExportRef{Provider: "mattermost", Instance: "instance", ChannelID: "channel", LinkGeneration: "link"}, nil)
	files.edit(func() { files.saveErr = errors.New("no space left") })
	id := h.executionOf(Primary)
	emitChatFileRequest(h, id, "chat", map[string]any{"path": "report"})
	if result := chatFileReply(h, id, "chat"); !result.OK || result.Message != "" {
		t.Fatalf("admission for a connected chat = %+v", result)
	}
	files.edit(func() {
		if len(files.copies) != 0 {
			t.Fatalf("copies = %v", files.copies)
		}
	})
}

func TestChatFileRequestRefusesAChatThatAppearsOrDisappearsWhileReading(t *testing.T) {
	linked := FileExportRef{Provider: "mattermost", Instance: "instance", ChannelID: "channel", LinkGeneration: "link"}
	for _, linkedFirst := range []bool{false, true} {
		var lookups atomic.Int32
		h := chatFileHarness(t, "claude", func(context.Context, string, string) (FileExportRef, int64, error) {
			if (lookups.Add(1) == 1) == linkedFirst {
				return linked, 0, nil
			}
			return FileExportRef{}, 0, ErrNoChatFileTarget
		}, func(context.Context, string, string, string, string, int64) ([]byte, error) {
			return []byte("data"), nil
		})
		id := h.executionOf(Primary)
		emitChatFileRequest(h, id, "changed", map[string]any{"path": "report"})
		if result := chatFileReply(h, id, "changed"); result.OK || result.Code != "chat_changed" {
			t.Fatalf("linked first=%t: %+v", linkedFirst, result)
		}
	}
}

func TestChatFileRequestWaitsForTheChatResolver(t *testing.T) {
	h := chatFileHarness(t, "claude", nil, func(context.Context, string, string, string, string, int64) ([]byte, error) {
		return []byte("data"), nil
	})
	id := h.executionOf(Primary)
	emitChatFileRequest(h, id, "early", map[string]any{"path": "report"})
	if result := chatFileReply(h, id, "early"); result.OK || result.Code != "export_unavailable" {
		t.Fatalf("request before the resolver = %+v", result)
	}
}

func TestChatFileRequestReturnsTheReasonForARefusedWorkspaceFile(t *testing.T) {
	ref := FileExportRef{Provider: "mattermost", Instance: "instance", ChannelID: "channel", LinkGeneration: "link"}
	for _, tc := range []struct {
		name, code string
		err        error
	}{
		{"oversized", "file_too_large", appRuntime.ErrFileTooLarge},
		{"missing", "file_unavailable", appRuntime.ErrFileNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := chatFileHarness(t, "claude", func(context.Context, string, string) (FileExportRef, int64, error) {
				return ref, 4096, nil
			}, func(context.Context, string, string, string, string, int64) ([]byte, error) {
				return nil, tc.err
			})
			id := h.executionOf(Primary)
			emitChatFileRequest(h, id, "refused", map[string]any{"path": "report"})
			if result := chatFileReply(h, id, "refused"); result.OK || result.Code != tc.code {
				t.Fatalf("refusal = %+v", result)
			}
			if got := h.eventsOf(EventAgentFileExport); len(got) != 0 {
				t.Fatalf("refused request published %d exports", len(got))
			}
		})
	}
}

func chatFileHarness(t *testing.T, provider string, resolve ChatFileTarget, read chatFileReaderFunc) *harness {
	t.Helper()
	h := newBareHarness(t)
	h.service.SetChatFileExports(read, resolve)
	input := h.createRequest(provider, "claude")
	input.Peer = nil
	p, err := h.service.Create(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = p
	h.startParticipants()
	h.eventually("solo primary is ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.attached(Primary)
	id := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.processes[id].record.RuntimeIncarnation = "runtime-incarnation"
	})
	return h
}

func emitChatFileRequest(h *harness, id, requestID string, fields map[string]any) {
	fields["type"], fields["peer_request_id"], fields["deadline_at"] = execution.ChatFileRequestType, requestID, time.Now().Add(30*time.Second)
	data, _ := json.Marshal(fields)
	h.executions.push(id, "peer", string(data))
}

func chatFileReply(h *harness, id, requestID string) execution.PeerDecision {
	h.t.Helper()
	var decision execution.PeerDecision
	h.eventually("peer reply", func() bool {
		p := h.executions.process(id)
		if index := slices.Index(p.replied, requestID); index >= 0 {
			decision = p.replies[index]
			return true
		}
		return false
	})
	return decision
}

func TestChatFileRequestRechecksClosingAfterReading(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	target := FileExportRef{Provider: "mattermost", Instance: "instance", ChannelID: "channel", LinkGeneration: "generation"}
	h := chatFileHarness(t, "claude", func(context.Context, string, string) (FileExportRef, int64, error) {
		return target, 4, nil
	}, func(ctx context.Context, _ string, _ string, _ string, _ string, _ int64) ([]byte, error) {
		close(started)
		select {
		case <-release:
			return []byte("data"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	id := h.executionOf(Primary)
	emitChatFileRequest(h, id, "closing", map[string]any{"path": "report"})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("file read did not start")
	}
	h.onRunner(func(r *runner) { r.conv.StopStatus = StatusStopped })
	close(release)
	if result := chatFileReply(h, id, "closing"); result.OK || result.Code != "stale_process" {
		t.Fatalf("closing request = %+v", result)
	}
	if len(h.eventsOf(EventAgentFileExport)) != 0 {
		t.Fatal("a closing process exported a file")
	}
}

func TestChatFileReplayRejectsSameSizeChangedBytes(t *testing.T) {
	s := NewService(nil, nil, nil, nil)
	defer s.cancel()
	content := []byte("abcd")
	s.SetChatFileExports(chatFileReaderFunc(func(context.Context, string, string, string, string, int64) ([]byte, error) {
		return content, nil
	}), nil)
	file, err := s.checkChatFile(t.Context(), chatFileSource{relative: "file"}, 4)
	if err != nil {
		t.Fatal(err)
	}
	ref := FileExportRef{RelativePath: "file", SHA256: file.sha256}
	if data, err := s.ReadChatFileExport(t.Context(), "owner", ref, 4); err != nil || string(data) != "abcd" {
		t.Fatalf("unchanged file = %q, %v", data, err)
	}
	content = []byte("dcba")
	if data, err := s.ReadChatFileExport(t.Context(), "owner", ref, 4); !errors.Is(err, ErrChatFileGone) || data != nil {
		t.Fatalf("changed file = %q, %v", data, err)
	}
}

func TestChatFileRequestDoesNotAcknowledgeAnUnsavedExport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := FileExportRef{Provider: "mattermost", Instance: "instance", ChannelID: "channel", LinkGeneration: "generation"}
		h := chatFileHarness(t, "claude", func(context.Context, string, string) (FileExportRef, int64, error) {
			return target, 4, nil
		}, func(context.Context, string, string, string, string, int64) ([]byte, error) {
			return []byte("data"), nil
		})
		var refusedWrite atomic.Bool
		h.fault(func(m *memoryRepository, _ *fakeExecutions) {
			m.failReplace = func(value Conversation) bool {
				if slices.ContainsFunc(value.Outbox, func(event Event) bool { return event.Type == EventAgentFileExport }) {
					refusedWrite.Store(true)
					return true
				}
				return false
			}
		})
		id := h.executionOf(Primary)
		emitChatFileRequest(h, id, "save", map[string]any{"path": "report"})
		h.eventually("export save was attempted", refusedWrite.Load)
		if len(h.executions.process(id).replied) != 0 || len(h.eventsOf(EventAgentFileExport)) != 0 {
			t.Fatal("an unsaved export was exposed or acknowledged")
		}
		h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
		if result := chatFileReply(h, id, "save"); !result.OK || len(h.eventsOf(EventAgentFileExport)) != 1 {
			t.Fatalf("export was not committed once after recovery: %+v", result)
		}
	})
}
