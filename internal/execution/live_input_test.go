package execution

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
)

// liveInputService has one running live-input execution of the agent session.
func liveInputService(t *testing.T) (*Service, *agentExecutionRuntime) {
	t.Helper()
	runtime := newAgentExecutionRuntime()
	sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	live := Record{ID: "live", OwnerID: "owner", SessionID: "session", Status: StateRunning, LiveInput: true, RuntimeIncarnation: "incarnation"}
	// stale belongs to a runtime incarnation the sandbox no longer has.
	stale := live
	stale.ID, stale.RuntimeIncarnation = "stale", "previous-incarnation"
	repository := &executionRepo{records: map[string]Record{"live": live, "stale": stale}, keys: map[string]string{}}
	service, err := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return service, runtime
}

// The pair resends a system notice to the same process only after
// input that certainly did not arrive. Input marks those errors, and only
// those: a reply lost after the runtime wrote the bytes stays ambiguous.
func TestLiveInputMarksOnlyCertainNonDelivery(t *testing.T) {
	service, runtime := liveInputService(t)
	ctx := context.Background()
	if err := service.Input(ctx, "owner", "live", []byte("ok\n")); err != nil || runtime.inputs.Load() != 1 {
		t.Fatalf("accepted input = %v, writes %d", err, runtime.inputs.Load())
	}
	for name, err := range map[string]error{
		"unknown execution": service.Input(ctx, "owner", "missing", []byte("x\n")),
		"empty input":       service.Input(ctx, "owner", "live", nil),
		"stale runtime":     service.Input(ctx, "owner", "stale", []byte("x\n")),
	} {
		if !errors.Is(err, ErrInputNotDelivered) {
			t.Fatalf("%s: %v is not marked as not delivered", name, err)
		}
	}
	runtime.refuseInput.Store(true)
	if err := service.Input(ctx, "owner", "live", []byte("x\n")); !errors.Is(err, ErrInputNotDelivered) || !errors.Is(err, ErrInputClosed) {
		t.Fatalf("refused input = %v", err)
	}
	runtime.refuseInput.Store(false)
	for name, set := range map[string]*atomic.Bool{"input backpressure": &runtime.backpressureInput, "bridge did not open": &runtime.failOpen} {
		set.Store(true)
		if err := service.Input(ctx, "owner", "live", []byte("x\n")); !errors.Is(err, ErrInputNotDelivered) || runtime.inputs.Load() != 1 {
			t.Fatalf("%s: %v (writes %d) is not marked as not delivered", name, err, runtime.inputs.Load())
		}
		set.Store(false)
	}
	runtime.loseInputAck.Store(true)
	err := service.Input(ctx, "owner", "live", []byte("x\n"))
	if err == nil || errors.Is(err, ErrInputNotDelivered) || runtime.inputs.Load() != 2 {
		t.Fatalf("lost acknowledgement after the write = %v (writes %d): must stay ambiguous", err, runtime.inputs.Load())
	}
}

// The runtime agent's input_closed does not say whether the
// write began before the input closed, so it is ambiguous; V1 still learns
// that the input is closed.
func TestLiveInputClosedByTheRuntimeIsAmbiguous(t *testing.T) {
	service, runtime := liveInputService(t)
	runtime.closedInput.Store(true)
	err := service.Input(context.Background(), "owner", "live", []byte("x\n"))
	if !errors.Is(err, ErrInputClosed) || errors.Is(err, ErrInputNotDelivered) {
		t.Fatalf("closed input = %v", err)
	}
}

// Sequenced input is written at most once per sequence. A
// repeat after a lost answer writes nothing more; a sequence the runtime
// refused stays refused, also once the input reads again; only an explicit
// answer about the same execution, sequence and incarnation counts.
func TestLiveInputOnceWritesASequenceOnce(t *testing.T) {
	service, runtime := liveInputService(t)
	ctx := context.Background()
	written := false
	once := func(seq int64) (err error) {
		written, err = service.InputOnce(ctx, "owner", "live", seq, []byte("x\n"))
		return err
	}
	if err := once(1); err != nil || !written || runtime.inputs.Load() != 1 {
		t.Fatalf("first = %v (written %v), writes %d", err, written, runtime.inputs.Load())
	}
	if err := once(1); err != nil || written || runtime.inputs.Load() != 1 {
		t.Fatalf("repeat = %v (written %v), writes %d", err, written, runtime.inputs.Load())
	}
	runtime.loseInputAck.Store(true)
	if err := once(2); err == nil || errors.Is(err, ErrInputNotDelivered) || runtime.inputs.Load() != 2 {
		t.Fatalf("lost answer = %v, writes %d: must stay ambiguous", err, runtime.inputs.Load())
	}
	runtime.loseInputAck.Store(false)
	if err := once(2); err != nil || runtime.inputs.Load() != 2 {
		t.Fatalf("repeat after a lost answer = %v, writes %d", err, runtime.inputs.Load())
	}
	runtime.backpressureInput.Store(true)
	if err := once(3); !errors.Is(err, ErrInputNotAttempted) || !errors.Is(err, ErrInputBackpressure) || !errors.Is(err, ErrInputNotDelivered) {
		t.Fatalf("backpressure = %v", err)
	}
	runtime.backpressureInput.Store(false)
	if err := once(3); !errors.Is(err, ErrInputNotAttempted) || runtime.inputs.Load() != 2 {
		t.Fatalf("a refused sequence once the input reads = %v, writes %d", err, runtime.inputs.Load())
	}
	if err := once(4); err != nil || runtime.inputs.Load() != 3 {
		t.Fatalf("next sequence = %v, writes %d", err, runtime.inputs.Load())
	}
	if err := once(3); err == nil || errors.Is(err, ErrInputNotDelivered) || runtime.inputs.Load() != 3 {
		t.Fatalf("superseded sequence = %v, writes %d", err, runtime.inputs.Load())
	}
	runtime.closedInput.Store(true)
	if err := once(5); !errors.Is(err, ErrInputNotAttempted) || !errors.Is(err, ErrInputClosed) {
		t.Fatalf("closed input = %v", err)
	}
	runtime.closedInput.Store(false)
	runtime.wrongEcho.Store(true)
	if err := once(6); err == nil || errors.Is(err, ErrInputNotDelivered) {
		t.Fatalf("an answer about another sequence = %v", err)
	}
	runtime.wrongEcho.Store(false)
	// An error answer after the write began is not a refusal.
	runtime.failAfterWrite.Store(true)
	writes := runtime.inputs.Load()
	if err := once(7); err == nil || errors.Is(err, ErrInputNotDelivered) || runtime.inputs.Load() != writes+1 {
		t.Fatalf("an error after the write = %v, writes %d", err, runtime.inputs.Load()-writes)
	}
	runtime.failAfterWrite.Store(false)
	if err := once(7); err != nil || runtime.inputs.Load() != writes+1 {
		t.Fatalf("its repeat = %v, writes %d", err, runtime.inputs.Load()-writes)
	}
	// A write this call began that then failed may have reached the
	// process: not a replay, not a refusal; its repeat is the replay.
	runtime.writeFails.Store(true)
	writes = runtime.inputs.Load()
	if err := once(9); err == nil || errors.Is(err, ErrInputNotDelivered) || written || runtime.inputs.Load() != writes+1 {
		t.Fatalf("a failed write = %v (written %v), writes %d", err, written, runtime.inputs.Load()-writes)
	}
	runtime.writeFails.Store(false)
	if err := once(9); err != nil || written || runtime.inputs.Load() != writes+1 {
		t.Fatalf("its repeat = %v (written %v), writes %d", err, written, runtime.inputs.Load()-writes)
	}
	runtime.noInputOnce.Store(true)
	if err := once(10); !errors.Is(err, ErrInputOnceUnsupported) || !errors.Is(err, ErrInputNotDelivered) {
		t.Fatalf("an older runtime = %v", err)
	}
	if _, err := service.InputOnce(ctx, "owner", "stale", 1, []byte("x\n")); !errors.Is(err, ErrInputNotDelivered) || errors.Is(err, ErrInputNotAttempted) {
		t.Fatalf("stale runtime = %v: only this call wrote nothing", err)
	}
}
