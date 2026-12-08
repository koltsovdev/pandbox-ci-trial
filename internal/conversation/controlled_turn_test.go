package conversation

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

func TestControlledTurnCollectionWaitsForTheExactDrain(t *testing.T) {
	for _, kind := range []string{agents.Claude, agents.Codex} {
		t.Run(kind, func(t *testing.T) {
			h := adoptionHarness(t)
			sandbox := adoptableSandbox()
			sandbox.RuntimeIncarnation = "incarnation"
			h.sandboxes.existing[sandbox.ID] = sandbox
			var reads atomic.Int32
			h.sandboxes.readWorkspaceFile = func(id, incarnation, file string, limit int64) ([]byte, error) {
				reads.Add(1)
				if id != sandbox.ID || incarnation != sandbox.RuntimeIncarnation || limit != TurnResultLimit {
					return nil, fmt.Errorf("unexpected workspace binding: %s %s %s %d", id, incarnation, file, limit)
				}
				return []byte(file), nil
			}
			req := h.adoptRequest("controlled")
			req.ServiceControlled, req.Peer, req.PeerNative, req.PrimaryNative = true, nil, "", ""
			req.Primary.Kind, req.Primary.Model = kind, catalogModel(kind)
			var err error
			h.pair, err = h.service.Create(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("active conversation", func() bool { return h.snapshot().Status == StatusActive })
			deadline := h.clock.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
			turnInput := func(key, previous string) ControlledTurnRequest {
				return ControlledTurnRequest{Key: key, Previous: previous, Prompt: "Export the result",
					Instructions: "Trusted policy", WorkingDir: "/workspace/repo/source",
					ResultPath: "repo/source/result-" + key + ".json", Deadline: deadline, Model: req.Primary.Model, Effort: req.Primary.Effort}
			}
			first := turnInput(strings.Repeat("a", 64), "")
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.retainResources, f.holdResources = true, true
			})
			var lost atomic.Bool
			h.fault(func(m *memoryRepository, _ *fakeExecutions) {
				m.failReplace = func(c Conversation) bool {
					if c.ControlledTurn != nil && c.ControlledTurn.State == "queued" && !lost.Swap(true) {
						m.lostAcks = 1
					}
					return false
				}
			})
			_, err = h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, first)
			if err != nil && !errors.Is(err, ErrUnconfirmed) {
				t.Fatal(err)
			}
			h.restart()
			get := func(key string) ControlledTurn {
				t.Helper()
				turn, err := h.service.ControlledTurn(t.Context(), "owner", h.pair.ID, key)
				if err != nil {
					t.Fatal(err)
				}
				return turn
			}
			h.eventually("saved outcome while descendants live", func() bool {
				turn := get(first.Key)
				return turn.State == "completed" && !turn.Drained && turn.ExecutionID != ""
			})
			one := get(first.Key)
			if _, err := h.service.ControlledTurnResult(t.Context(), "owner", h.pair.ID, first.Key); !errors.Is(err, ErrTurnBusy) || reads.Load() != 0 {
				t.Fatalf("collection before drain: %v, reads %d", err, reads.Load())
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.holdResources, f.retainResources = false, false
			})
			h.executions.drain(one.ExecutionID)
			h.eventually("exact drain", func() bool {
				h.onRunner(func(r *runner) { r.housekeeping() })
				return get(first.Key).Drained
			})
			h.restart()
			var result []byte
			h.eventually("collect after Manager recovery", func() bool {
				result, err = h.service.ControlledTurnResult(t.Context(), "owner", h.pair.ID, first.Key)
				return err == nil
			})
			again, err := h.service.ControlledTurnResult(t.Context(), "owner", h.pair.ID, first.Key)
			replayed, replayErr := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, first)
			if err != nil || replayErr != nil || string(again) != first.ResultPath || string(again) != string(result) ||
				!lost.Load() || replayed.ExecutionID != one.ExecutionID || !replayed.Deadline.Equal(deadline) {
				t.Fatalf("operation identity changed on replay: %v %v", err, replayErr)
			}
			if _, err := h.service.ReleaseControlledTurn(t.Context(), "owner", h.pair.ID, first.Key); err != nil {
				t.Fatal(err)
			}
			updated := sandbox
			updated.RuntimeIncarnation = "new-incarnation"
			h.sandboxes.mu.Lock()
			h.sandboxes.existing[sandbox.ID] = updated
			h.sandboxes.mu.Unlock()
			second := turnInput(strings.Repeat("b", 64), first.Key)
			if _, err := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, second); err != nil {
				t.Fatal(err)
			}
			h.eventually("next turn on the same thread", func() bool { return get(second.Key).Drained })
			two := get(second.Key)
			if two.State != "completed" || two.NativeID != one.NativeID || two.Generation <= one.Generation || two.ExecutionID == one.ExecutionID ||
				!two.Deadline.Equal(deadline) || two.Incarnation != updated.RuntimeIncarnation {
				t.Fatalf("second turn changed thread or failed to drain: first=%+v second=%+v", one, two)
			}
			argv := h.executions.process(two.ExecutionID).record.Argv
			if kind == agents.Claude && (!slices.Contains(argv, "--safe-mode") || argValue(argv, "--resume") != one.NativeID) {
				t.Fatal("Claude resume lost its launch protections")
			}
			if kind == agents.Codex {
				resume := inputsWithMethod(t, h.executions.process(two.ExecutionID), "thread/resume")
				if len(resume) != 1 || resume[0]["params"].(map[string]any)["developerInstructions"] != second.Instructions {
					t.Fatal("Codex resume lost its launch instructions")
				}
			}
			if _, err := h.service.ControlledTurnResult(t.Context(), "owner", h.pair.ID, first.Key); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a successor did not fence the previous file: %v", err)
			}
		})
	}
}

func TestControlledTurnDoesNotRelaunchAfterProviderLoss(t *testing.T) {
	h := adoptionHarness(t)
	sandbox := adoptableSandbox()
	sandbox.RuntimeIncarnation = "incarnation"
	h.sandboxes.existing[sandbox.ID] = sandbox
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdNewTurns = true })
	create := h.adoptRequest("controlled")
	create.ServiceControlled, create.Peer, create.PeerNative, create.PrimaryNative = true, nil, "", ""
	create.Primary.Kind, create.Primary.Model = agents.Codex, catalogModel(agents.Codex)
	var err error
	h.pair, err = h.service.Create(t.Context(), create)
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("active conversation", func() bool { return h.snapshot().Status == StatusActive })
	key := strings.Repeat("a", 64)
	request := ControlledTurnRequest{Key: key, Prompt: "Write the result", Instructions: "Trusted policy",
		WorkingDir: "/workspace/repo", ResultPath: "repo/result-" + key + ".json",
		Deadline: h.clock.Now().Add(time.Hour), Model: create.Primary.Model, Effort: create.Primary.Effort}
	if _, err := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, request); err != nil {
		t.Fatal(err)
	}
	current := func() ControlledTurn {
		turn, err := h.service.ControlledTurn(t.Context(), "owner", h.pair.ID, key)
		if err != nil {
			t.Fatal(err)
		}
		return turn
	}
	h.eventually("native turn with a confirmed process", func() bool {
		turn := current()
		return turn.State == "running" && turn.ExecutionID != ""
	})
	lost := current()
	h.executions.end(lost.ExecutionID, 1)
	h.eventually("lost operation reached its drain", func() bool { return current().Drained })
	h.restart()
	replayed, err := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, request)
	if err != nil || replayed.State != "lost" || replayed.ExecutionID != lost.ExecutionID || replayed.Generation != lost.Generation {
		t.Fatalf("retry after provider loss changed its execution: %+v, %v", replayed, err)
	}
	if _, err := h.service.ControlledTurnResult(t.Context(), "owner", h.pair.ID, key); !errors.Is(err, ErrTurnResultUnavailable) {
		t.Fatalf("lost outcome allowed collection: %v", err)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		if len(f.order) != 1 {
			t.Fatalf("provider loss launched %d processes", len(f.order))
		}
	})
}

func TestControlledTurnStopSealSurvivesStartReplay(t *testing.T) {
	h, request := controlledTurnHarness(t)
	sealed, err := stopControlledFixture(t, h, request)
	if err != nil || sealed.Key != request.Key || sealed.State != "interrupted" ||
		!sealed.StopRequested || !sealed.Drained || sealed.Released || sealed.ExecutionID != "" ||
		sealed.MessageID == "" || !sealed.Deadline.Equal(request.Deadline) {
		t.Fatalf("stop did not seal the unadmitted turn: %+v, %v", sealed, err)
	}

	h.restart()
	replayed, err := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, request)
	if err != nil || replayed.MessageID != sealed.MessageID || replayed.State != sealed.State ||
		!replayed.Drained || !replayed.StopRequested || replayed.ExecutionID != "" ||
		!replayed.Deadline.Equal(sealed.Deadline) {
		t.Fatalf("start replay did not return the durable seal: %+v, %v", replayed, err)
	}
	if _, err := h.service.ControlledTurnResult(t.Context(), "owner", h.pair.ID, request.Key); !errors.Is(err, ErrTurnResultUnavailable) {
		t.Fatalf("unadmitted turn exposed a result: %v", err)
	}
	requireControlledExecutions(t, h)
	if admitted := h.stored().MessageSeq; admitted != 0 {
		t.Fatalf("the sealed turn admitted %d messages", admitted)
	}
}

func TestControlledRunningTurnStopAndDeadlineWaitForExactDrain(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		result error
		expire bool
	}{
		{name: "stop", result: ErrTurnResultUnavailable},
		{name: "deadline", result: ErrTurnDeadline, expire: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h, request := controlledTurnHarness(t)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.holdNewTurns, f.slowCancels = true, true
				f.retainResources, f.holdResources = true, true
			})
			running := startRunningControlledTurn(t, h, request)
			if scenario.expire {
				h.clock.Add(request.Deadline.Sub(h.clock.Now()) - time.Millisecond)
				h.housekeep(1)
				if reasons := h.cancelReasons(); len(reasons) != 0 {
					t.Fatalf("turn was canceled before its deadline: %v", reasons)
				}
				h.clock.Add(time.Millisecond)
				h.housekeep(1)
			} else {
				changed := request
				changed.Deadline = request.Deadline.Add(time.Second)
				if _, err := stopControlledFixture(t, h, changed); !errors.Is(err, ErrIdempotencyConflict) {
					t.Fatalf("stop changed the admitted deadline: %v", err)
				}
				if stopped, err := stopControlledFixture(t, h, request); err != nil || !stopped.StopRequested || stopped.Drained {
					t.Fatalf("stop did not persist a pending cancellation: %+v, %v", stopped, err)
				}
			}
			var canceled []string
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { canceled = slices.Clone(f.cancels) })
			if !slices.Equal(canceled, []string{running.ExecutionID}) {
				t.Fatalf("canceled executions = %v, want %s", canceled, running.ExecutionID)
			}
			requireControlledTurnBusy(t, h, request.Key)

			h.executions.end(running.ExecutionID, 143)
			h.eventually("terminal turn with retained resources", func() bool {
				h.housekeep(1)
				turn := readControlledFixture(t, h, request.Key)
				return turn.State == "interrupted" && !turn.Drained
			})
			requireControlledTurnBusy(t, h, request.Key)

			h.executions.drain(running.ExecutionID)
			h.eventually("exact controlled execution drained", func() bool {
				h.housekeep(1)
				return readControlledFixture(t, h, request.Key).Drained
			})
			got := readControlledFixture(t, h, request.Key)
			if got.ExecutionID != running.ExecutionID || got.Generation != running.Generation ||
				got.NativeTurnID != running.NativeTurnID || !got.Deadline.Equal(request.Deadline) ||
				got.State != "interrupted" || got.Released {
				t.Fatalf("drain changed the original turn binding: started %+v, drained %+v", running, got)
			}
			if _, err := h.service.ControlledTurnResult(t.Context(), "owner", h.pair.ID, request.Key); !errors.Is(err, scenario.result) {
				t.Fatalf("collection after %s: got %v, want %v", scenario.name, err, scenario.result)
			}
			if released, err := h.service.ReleaseControlledTurn(t.Context(), "owner", h.pair.ID, request.Key); err != nil || !released.Released {
				t.Fatalf("exact drain did not permit release: %+v, %v", released, err)
			}
			requireControlledExecutions(t, h, running.ExecutionID)
		})
	}
}

func TestControlledTurnPredecessorFencesStartAndStop(t *testing.T) {
	h, first := controlledTurnHarness(t)
	second := first
	second.Key, second.Previous = strings.Repeat("b", 64), first.Key
	second.ResultPath = "repo/result-" + second.Key + ".json"
	requireFenced := func(request ControlledTurnRequest) {
		t.Helper()
		if _, err := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, request); !errors.Is(err, ErrTurnBusy) {
			t.Fatalf("start accepted predecessor %q: %v", request.Previous, err)
		}
		if _, err := stopControlledFixture(t, h, request); !errors.Is(err, ErrTurnBusy) {
			t.Fatalf("stop accepted predecessor %q: %v", request.Previous, err)
		}
	}

	requireFenced(second)
	if _, err := stopControlledFixture(t, h, first); err != nil {
		t.Fatal(err)
	}
	requireFenced(second)
	if released, err := h.service.ReleaseControlledTurn(t.Context(), "owner", h.pair.ID, first.Key); err != nil || !released.Released {
		t.Fatalf("could not release the sealed predecessor: %+v, %v", released, err)
	}
	stale := second
	stale.Previous = strings.Repeat("c", 64)
	requireFenced(stale)
	requireControlledExecutions(t, h)

	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdNewTurns = true })
	running := startRunningControlledTurn(t, h, second)
	requireFenced(first)
	if _, err := h.service.ControlledTurn(t.Context(), "owner", h.pair.ID, first.Key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("superseded turn remains current: %v", err)
	}
	if got := readControlledFixture(t, h, second.Key); got.MessageID != running.MessageID || got.StopRequested {
		t.Fatalf("stale command changed the current turn: %+v", got)
	}
	requireControlledExecutions(t, h, running.ExecutionID)
}

func TestControlledTurnChangedFingerprintConflictsWithSavedAdmission(t *testing.T) {
	h, request := controlledTurnHarness(t)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdNewTurns = true })
	running := startRunningControlledTurn(t, h, request)
	h.restart()

	changed := request
	changed.Instructions = "Different trusted instructions"
	if _, err := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("same key admitted a changed request: %v", err)
	}
	replayed, err := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, request)
	if err != nil || replayed.MessageID != running.MessageID || replayed.ExecutionID != running.ExecutionID ||
		replayed.Generation != running.Generation || replayed.Instructions != request.Instructions ||
		!replayed.Deadline.Equal(request.Deadline) {
		t.Fatalf("replay lost the original binding: %+v, %v", replayed, err)
	}
	requireControlledExecutions(t, h, running.ExecutionID)
	if admitted := h.stored().MessageSeq; admitted != 1 {
		t.Fatalf("same key admitted %d messages", admitted)
	}
}

func controlledTurnHarness(t *testing.T) (*harness, ControlledTurnRequest) {
	t.Helper()
	h := adoptionHarness(t)
	sandbox := adoptableSandbox()
	sandbox.RuntimeIncarnation = "incarnation"
	h.sandboxes.existing[sandbox.ID] = sandbox
	h.sandboxes.readWorkspaceFile = func(_, _, _ string, _ int64) ([]byte, error) {
		t.Error("an interrupted, expired or unadmitted turn reached the file reader")
		return nil, ErrTurnResultUnavailable
	}
	create := h.adoptRequest("controlled")
	create.ServiceControlled, create.Peer, create.PeerNative, create.PrimaryNative = true, nil, "", ""
	create.Primary.Kind, create.Primary.Model = agents.Codex, catalogModel(agents.Codex)
	var err error
	h.pair, err = h.service.Create(t.Context(), create)
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("active conversation", func() bool { return h.snapshot().Status == StatusActive })
	key := strings.Repeat("a", 64)
	return h, ControlledTurnRequest{Key: key, Prompt: "Write the result", Instructions: "Trusted policy",
		WorkingDir: "/workspace/repo", ResultPath: "repo/result-" + key + ".json",
		Deadline: h.clock.Now().Add(time.Minute).UTC().Truncate(time.Millisecond), Model: create.Primary.Model, Effort: create.Primary.Effort}
}

func readControlledFixture(t *testing.T, h *harness, key string) ControlledTurn {
	t.Helper()
	turn, err := h.service.ControlledTurn(t.Context(), "owner", h.pair.ID, key)
	if err != nil {
		t.Fatal(err)
	}
	return turn
}

func startRunningControlledTurn(t *testing.T, h *harness, request ControlledTurnRequest) ControlledTurn {
	t.Helper()
	if _, err := h.service.StartControlledTurn(t.Context(), "owner", h.pair.ID, request); err != nil {
		t.Fatal(err)
	}
	h.eventually("bound native turn running", func() bool {
		turn := readControlledFixture(t, h, request.Key)
		return turn.State == "running" && turn.ExecutionID != "" && turn.NativeTurnID != "" && turn.Generation > 0
	})
	return readControlledFixture(t, h, request.Key)
}

func stopControlledFixture(t *testing.T, h *harness, request ControlledTurnRequest) (ControlledTurn, error) {
	t.Helper()
	return h.service.StopControlledTurn(t.Context(), "owner", h.pair.ID, request.Key,
		StopControlledTurnRequest{Previous: request.Previous, Deadline: request.Deadline})
}

func requireControlledTurnBusy(t *testing.T, h *harness, key string) {
	t.Helper()
	if _, err := h.service.ReleaseControlledTurn(t.Context(), "owner", h.pair.ID, key); !errors.Is(err, ErrTurnBusy) {
		t.Fatalf("release before exact drain: %v", err)
	}
	if _, err := h.service.ControlledTurnResult(t.Context(), "owner", h.pair.ID, key); !errors.Is(err, ErrTurnBusy) {
		t.Fatalf("collection before exact drain: %v", err)
	}
}

func requireControlledExecutions(t *testing.T, h *harness, want ...string) {
	t.Helper()
	h.housekeep(1)
	var got []string
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { got = slices.Clone(f.order) })
	if !slices.Equal(got, want) {
		t.Fatalf("executions = %v, want %v", got, want)
	}
}
