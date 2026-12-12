package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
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
		{"unlinked", "chat_not_connected", ErrNoChatFileTarget, map[string]any{"path": "report"}},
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
	h.service.SetChatFileExports(read, resolve, func(string) bool { return true })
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
	}), nil, nil)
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
