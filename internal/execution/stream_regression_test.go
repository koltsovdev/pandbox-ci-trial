package execution

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type streamFixture struct {
	executionRuntime
	page      func(int, uint64) agentSubscriptionMessage
	queue     []agentSubscriptionMessage
	requests  int
	livePages bool
	closed    bool
}

func (f *streamFixture) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return f, nil
}
func (f *streamFixture) Identity() appRuntime.AgentIdentity { return appRuntime.AgentIdentity{} }
func (f *streamFixture) Close() error                       { f.closed = true; return nil }
func (f *streamFixture) Send(_ context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var req struct {
		RequestID string `json:"request_id"`
		After     uint64 `json:"after_cursor"`
	}
	_ = json.Unmarshal(raw, &req)
	f.requests++
	page := f.page(f.requests, req.After)
	if page.Type == "" {
		page.Type = "execution.subscribe.result"
	}
	page.RequestID = req.RequestID
	f.queue = append(f.queue, page)
	return nil
}
func (f *streamFixture) Receive(ctx context.Context, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(f.queue) == 0 {
		if !f.livePages {
			return context.DeadlineExceeded
		}
		page := f.page(f.requests+1, uint64(f.requests))
		page.Type = "execution.state"
		page.RequestID = ""
		raw, _ := json.Marshal(page)
		return json.Unmarshal(raw, value)
	}
	raw, _ := json.Marshal(f.queue[0])
	f.queue = f.queue[1:]
	return json.Unmarshal(raw, value)
}
func streamPage(status State, earliest, latest uint64, chunks ...agentOutputChunk) agentSubscriptionMessage {
	return agentSubscriptionMessage{Execution: agentExecution{ID: "job", RuntimeIncarnation: "incarnation", Status: status, OutputComplete: status.Terminal()}, Output: agentOutputRange{EarliestCursor: earliest, LatestCursor: latest, Chunks: chunks, Truncated: earliest > 1}}
}
func streamRecord() Record {
	return Record{ID: "job", OwnerID: "owner", SessionID: "session", RuntimeIncarnation: "incarnation", Status: StateRunning}
}

type reconnectStreamRuntime struct {
	executionRuntime
	bridges []*streamFixture
	opens   int
}

func (r *reconnectStreamRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if r.opens >= len(r.bridges) {
		return nil, io.EOF
	}
	bridge := r.bridges[r.opens]
	r.opens++
	return bridge, nil
}

func TestStreamStaleAuthorityRetriesReadableJournalFromDeliveredCursor(t *testing.T) {
	first := &streamFixture{page: func(n int, after uint64) agentSubscriptionMessage {
		if n == 1 {
			page := streamPage(StateRunning, 1, 2, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "YQ=="})
			page.Output.HasMore = true
			return page
		}
		if after != 1 {
			t.Fatalf("subscription lost delivered cursor: %d", after)
		}
		// Old frozen runtimes return this without a retryable flag.
		return agentSubscriptionMessage{AgentMessage: appRuntime.AgentMessage{Type: "error", Code: "stale_manager"}}
	}}
	second := &streamFixture{page: func(_ int, after uint64) agentSubscriptionMessage {
		if after != 1 {
			t.Fatalf("new bridge did not resume at delivered cursor: %d", after)
		}
		return streamPage(StateSucceeded, 1, 2,
			agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "YQ=="},
			agentOutputChunk{Cursor: 2, Stream: "stdout", Data: "Yg=="})
	}}
	runtime := &reconnectStreamRuntime{bridges: []*streamFixture{first, second}}
	s, _ := checkpointService(t, runtime, checkpointRecords(streamRecord()), 2)
	var cursor uint64
	var cursors []uint64
	var output string
	terminals := 0
	emit := func(frame StreamFrame) error {
		if frame.Output != nil {
			cursor = frame.Output.Sequence
			cursors = append(cursors, cursor)
			data, _ := base64.StdEncoding.DecodeString(frame.Output.Data)
			output += string(data)
		}
		if frame.Kind == "terminal" {
			terminals++
		}
		return nil
	}
	err := s.Stream(t.Context(), "owner", "job", cursor, emit)
	var failure *StreamError
	if !errors.As(err, &failure) || failure.Code != "stale_manager" || !failure.Retryable || failure.ID != "job" || failure.RuntimeIncarnation != "incarnation" {
		t.Fatalf("stale subscription must be retryable: %v", err)
	}
	if cursor != 1 || terminals != 0 || !first.closed {
		t.Fatalf("failed read changed delivery boundary: cursor=%d terminals=%d closed=%t", cursor, terminals, first.closed)
	}
	record, err := s.Get(t.Context(), "owner", "job")
	if err != nil || record.OutputComplete || record.OutputUnavailable || record.Status != StateRunning {
		t.Fatalf("fencing sealed the journal: %+v %v", record, err)
	}
	if err := s.Stream(t.Context(), "owner", "job", cursor, emit); err != nil {
		t.Fatal(err)
	}
	if output != "ab" || !reflect.DeepEqual(cursors, []uint64{1, 2}) || terminals != 1 || runtime.opens != 2 || !second.closed {
		t.Fatalf("reconnect lost or duplicated output: output=%q cursors=%v terminals=%d opens=%d", output, cursors, terminals, runtime.opens)
	}
}

func TestStreamContinuousBeyondHistoryCapacity(t *testing.T) {
	raw := bytes.Repeat([]byte("x"), 128<<10)
	encoded := base64.StdEncoding.EncodeToString(raw)
	f := &streamFixture{livePages: true, page: func(n int, after uint64) agentSubscriptionMessage {
		status := StateRunning
		if n == 80 {
			status = StateSucceeded
		}
		return streamPage(status, uint64(n), uint64(n), agentOutputChunk{Cursor: uint64(n), Stream: "stdout", Data: encoded})
	}}
	s, _ := checkpointService(t, f, checkpointRecords(streamRecord()), 2)
	count := 0
	err := s.Stream(t.Context(), "owner", "job", 0, func(frame StreamFrame) error {
		if frame.Kind == "gap" {
			t.Fatal("up-to-date consumer was given a gap")
		}
		if frame.Output != nil {
			count++
			if frame.Output.Sequence != uint64(count) || frame.Output.Data != encoded {
				t.Fatal("chunk altered")
			}
		}
		return nil
	})
	if err != nil || count != 80 || !f.closed {
		t.Fatalf("count=%d closed=%t err=%v", count, f.closed, err)
	}
}
func TestStreamPreservesCompleteCapacityBoundaryChunk(t *testing.T) {
	// The old prefix had only three bytes remaining at this boundary. Lifetime
	// capacity cannot shorten the following chunk under its immutable cursor.
	raw := bytes.Repeat([]byte("x"), 128<<10)
	f := &streamFixture{livePages: true, page: func(n int, after uint64) agentSubscriptionMessage {
		data := raw
		status := StateRunning
		if n == 32 {
			data = raw[:len(raw)-3]
		}
		if n == 33 {
			data = []byte("whole-event")
			status = StateSucceeded
		}
		return streamPage(status, uint64(n), uint64(n), agentOutputChunk{Cursor: uint64(n), Stream: "stdout", Data: base64.StdEncoding.EncodeToString(data)})
	}}
	s, _ := checkpointService(t, f, checkpointRecords(streamRecord()), 1)
	var last string
	if err := s.Stream(t.Context(), "owner", "job", 0, func(frame StreamFrame) error {
		if frame.Output != nil {
			last = frame.Output.Data
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if last != base64.StdEncoding.EncodeToString([]byte("whole-event")) {
		t.Fatal("chunk shortened")
	}
}
func TestStreamGapBoundariesAndFutureCursor(t *testing.T) {
	for _, test := range []struct {
		name  string
		after uint64
		gap   bool
		bad   bool
	}{{"zero", 0, true, false}, {"incident", 1280, true, false}, {"edge", 2295, false, false}, {"head", 2296, false, false}, {"future", 2297, false, true}} {
		t.Run(test.name, func(t *testing.T) {
			f := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
				return streamPage(StateSucceeded, 2296, 2296, agentOutputChunk{Cursor: 2296, Stream: "stdout", Data: "eA=="})
			}}
			s, _ := checkpointService(t, f, checkpointRecords(streamRecord()), 1)
			kinds := []string{}
			err := s.Stream(t.Context(), "owner", "job", test.after, func(frame StreamFrame) error {
				kinds = append(kinds, frame.Kind)
				if frame.Gap != nil && (frame.Gap.MissingFrom != test.after+1 || frame.Gap.MissingThrough != 2295) {
					t.Fatal("wrong gap", frame.Gap)
				}
				return nil
			})
			if test.bad {
				var se *StreamError
				if !errors.As(err, &se) || se.Code != "invalid_cursor" {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			gap := len(kinds) > 1 && kinds[1] == "gap"
			if gap != test.gap || kinds[len(kinds)-1] != "terminal" {
				t.Fatal(kinds)
			}
		})
	}
}
func TestStreamWriteFailureDoesNotReadAheadOrCancel(t *testing.T) {
	f := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
		return streamPage(StateRunning, 1, 2, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "eA=="}, agentOutputChunk{Cursor: 2, Stream: "stdout", Data: "eA=="})
	}}
	after := uint64(0)
	err := readAgentStream(t.Context(), f, streamRecord(), &after, func(frame StreamFrame) error {
		if frame.Output != nil {
			return io.ErrClosedPipe
		}
		return nil
	})
	if !errors.Is(err, io.ErrClosedPipe) || after != 0 || f.requests != 1 {
		t.Fatal(after, f.requests, err)
	}
}
func readTestOutput(t *testing.T, s *Service, id string) []Event {
	t.Helper()
	var out []Event
	err := s.Stream(t.Context(), "owner", id, 0, func(f StreamFrame) error {
		if f.Output != nil {
			out = append(out, *f.Output)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStreamRereadsInterleavedLiveOutputBeforeTerminal(t *testing.T) {
	f := &streamFixture{}
	f.page = func(n int, after uint64) agentSubscriptionMessage {
		if n == 1 {
			f.queue = append(f.queue, agentSubscriptionMessage{AgentMessage: appRuntime.AgentMessage{Type: "execution.output"}, ExecutionID: "job", Cursor: 2, Stream: "stdout", Data: "Yg=="}, agentSubscriptionMessage{AgentMessage: appRuntime.AgentMessage{Type: "execution.state"}, Execution: agentExecution{ID: "job", RuntimeIncarnation: "incarnation", Status: StateSucceeded, OutputComplete: true}})
			return streamPage(StateRunning, 1, 2, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "YQ=="})
		}
		if after != 1 {
			t.Fatalf("unsent live cursor acknowledged: %d", after)
		}
		return streamPage(StateSucceeded, 1, 2, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "YQ=="}, agentOutputChunk{Cursor: 2, Stream: "stdout", Data: "Yg=="})
	}
	s, _ := checkpointService(t, f, checkpointRecords(streamRecord()), 2)
	var kinds []string
	var data string
	err := s.Stream(t.Context(), "owner", "job", 0, func(frame StreamFrame) error {
		kinds = append(kinds, frame.Kind)
		if frame.Output != nil {
			raw, _ := base64.StdEncoding.DecodeString(frame.Output.Data)
			data += string(raw)
		}
		return nil
	})
	if err != nil || data != "ab" || kinds[len(kinds)-1] != "terminal" {
		t.Fatalf("data=%q frames=%v error=%v", data, kinds, err)
	}
}

func TestStreamRejectsIdentityAndBounds(t *testing.T) {
	for _, name := range []string{"identity", "range", "cursor", "encoding"} {
		t.Run(name, func(t *testing.T) {
			f := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
				p := streamPage(StateSucceeded, 1, 1, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "eA=="})
				switch name {
				case "identity":
					p.Execution.RuntimeIncarnation = "replacement"
				case "range":
					p.Output.EarliestCursor = 3
				case "cursor":
					p.Output.Chunks[0].Cursor = 2
				case "encoding":
					p.Output.Chunks[0].Data = "not base64"
				}
				return p
			}}
			s, _ := checkpointService(t, f, checkpointRecords(streamRecord()), 2)
			output := 0
			err := s.Stream(t.Context(), "owner", "job", 0, func(frame StreamFrame) error {
				if frame.Output != nil {
					output++
				}
				return nil
			})
			var typed *StreamError
			if !errors.As(err, &typed) || output != 0 {
				t.Fatalf("error=%v outputs=%d", err, output)
			}
		})
	}
}

func TestStreamRetentionMovesDuringReplay(t *testing.T) {
	f := &streamFixture{page: func(n int, after uint64) agentSubscriptionMessage {
		if n == 1 {
			return streamPage(StateRunning, 1, 4, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "YQ=="})
		}
		return streamPage(StateSucceeded, 4, 4, agentOutputChunk{Cursor: 4, Stream: "stdout", Data: "ZA=="})
	}}
	s, _ := checkpointService(t, f, checkpointRecords(streamRecord()), 2)
	var cursors []uint64
	var gap *StreamGap
	err := s.Stream(t.Context(), "owner", "job", 0, func(frame StreamFrame) error {
		if frame.Output != nil {
			cursors = append(cursors, frame.Output.Sequence)
		}
		if frame.Gap != nil {
			gap = frame.Gap
		}
		return nil
	})
	if err != nil || len(cursors) != 2 || cursors[0] != 1 || cursors[1] != 4 || gap == nil || gap.MissingFrom != 2 || gap.MissingThrough != 3 {
		t.Fatalf("cursors=%v gap=%+v err=%v", cursors, gap, err)
	}
}

type unavailableJournalRuntime struct{ executionRuntime }

func (unavailableJournalRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return nil, io.EOF
}
func TestStreamTemporaryUnavailabilityDoesNotSealTerminalOutput(t *testing.T) {
	record := streamRecord()
	record.Status = StateCanceled
	record.LatestCursor = 10
	repository := checkpointRecords(record)
	s, _ := checkpointService(t, &unavailableJournalRuntime{}, repository, 2)
	frames := 0
	err := s.Stream(t.Context(), "owner", "job", 5, func(StreamFrame) error { frames++; return nil })
	var streamErr *StreamError
	if !errors.As(err, &streamErr) || !streamErr.Retryable || frames != 0 {
		t.Fatalf("frames=%d err=%v", frames, err)
	}
	got, err := s.Get(t.Context(), "owner", "job")
	if err != nil || got.OutputComplete || got.OutputUnavailable {
		t.Fatalf("temporary disconnect sealed output: %+v %v", got, err)
	}
}

func TestStreamConfirmedLossPreservesTerminalAndDeclaresOnlyMissingRange(t *testing.T) {
	record := streamRecord()
	record.Status, record.LatestCursor = StateCanceled, 10
	s, sessions := checkpointService(t, &unavailableJournalRuntime{}, checkpointRecords(record), 2)
	sessions.record.RuntimeIncarnation = "replacement"
	var kinds []string
	err := s.Stream(t.Context(), "owner", "job", 5, func(frame StreamFrame) error {
		kinds = append(kinds, frame.Kind)
		if frame.State != nil && (!frame.State.OutputComplete || !frame.State.OutputUnavailable || frame.State.Status != StateCanceled) {
			t.Fatalf("invalid durable loss: %+v", frame)
		}
		if frame.Gap != nil && (frame.Gap.Reason != "output_unavailable" || frame.Gap.MissingFrom != 6 || frame.Gap.MissingThrough != 10) {
			t.Fatalf("wrong unavailable gap: %+v", frame.Gap)
		}
		return nil
	})
	if err != nil || len(kinds) != 3 || kinds[0] != "state" || kinds[1] != "gap" || kinds[2] != "terminal" {
		t.Fatalf("frames=%v err=%v", kinds, err)
	}
	got, err := s.Get(t.Context(), "owner", "job")
	if err != nil || !got.OutputComplete || !got.OutputUnavailable {
		t.Fatalf("GET differs from SSE: %+v %v", got, err)
	}
}

func TestCaptureFailureWithUnavailablePayloadIsFiniteAndKeepsTerminal(t *testing.T) {
	for _, status := range []State{StateRunning, StateSucceeded} {
		t.Run(string(status), func(t *testing.T) {
			f := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
				page := streamPage(status, 1, 10)
				page.Execution.OutputUnavailable = true
				page.Execution.OutputComplete = true
				return page
			}}
			s, _ := checkpointService(t, f, checkpointRecords(streamRecord()), 1)
			terminal := false
			gap := false
			err := s.Stream(t.Context(), "owner", "job", 0, func(frame StreamFrame) error {
				if frame.Gap != nil {
					gap = frame.Gap.Reason == "output_unavailable" && frame.Gap.MissingFrom == 1 && frame.Gap.MissingThrough == 10
				}
				if frame.Kind == "terminal" {
					terminal = true
					if !frame.State.OutputUnavailable {
						t.Fatal("capture failure hidden")
					}
				}
				return nil
			})
			if status.Terminal() {
				if err != nil || !terminal || !gap {
					t.Fatalf("terminal lost: %v", err)
				}
			} else {
				var failure *StreamError
				if !errors.As(err, &failure) || failure.Retryable || failure.Code != "output_history_unavailable" || !gap {
					t.Fatalf("capture failure is not finite: %v", err)
				}
			}
			if f.requests != 1 {
				t.Fatal("unavailable payload was retried")
			}
		})
	}
}

func TestUnavailableCapturePreservesReadablePages(t *testing.T) {
	chunk := base64.StdEncoding.EncodeToString(make([]byte, 128<<10))
	f := &streamFixture{page: func(n int, after uint64) agentSubscriptionMessage {
		page := streamPage(StateSucceeded, 1, 4,
			agentOutputChunk{Cursor: after + 1, Stream: "stdout", Data: chunk},
			agentOutputChunk{Cursor: after + 2, Stream: "stdout", Data: chunk})
		page.Execution.OutputUnavailable = true
		page.Execution.OutputFailure = "execution_record_write_failed"
		page.Output.HasMore = after < 2
		return page
	}}
	after := uint64(0)
	count, gaps := 0, 0
	err := readAgentStream(t.Context(), f, streamRecord(), &after, func(frame StreamFrame) error {
		if frame.Output != nil {
			count++
		}
		if frame.Gap != nil {
			gaps++
			t.Logf("gap over available journal: %+v", frame.Gap)
		}
		return nil
	})
	if err != nil || count != 4 || gaps != 0 {
		t.Fatalf("readable events=%d/4, gaps=%d, range requests=%d, err=%v", count, gaps, f.requests, err)
	}
}

func TestUnavailableCaptureSkipsOnlyConfirmedMissingTail(t *testing.T) {
	f := &streamFixture{page: func(n int, after uint64) agentSubscriptionMessage {
		page := streamPage(StateSucceeded, 1, 4)
		page.Execution.OutputUnavailable = true
		if n == 1 {
			page.Output.Chunks = []agentOutputChunk{
				{Cursor: 1, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte("first"))},
				{Cursor: 2, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte("second"))},
			}
			page.Output.HasMore = true
		} else if after != 2 {
			t.Fatalf("readable prefix was skipped: after=%d", after)
		}
		return page
	}}
	after := uint64(0)
	var kinds []string
	err := readAgentStream(t.Context(), f, streamRecord(), &after, func(frame StreamFrame) error {
		kinds = append(kinds, frame.Kind)
		if frame.Gap != nil && (frame.Gap.RequestedCursor != 2 || frame.Gap.MissingFrom != 3 || frame.Gap.MissingThrough != 4 || frame.Gap.Reason != "output_unavailable") {
			t.Fatalf("gap includes readable prefix: %+v", frame.Gap)
		}
		return nil
	})
	if err != nil || f.requests != 2 || after != 4 || !reflect.DeepEqual(kinds, []string{"state", "output", "output", "state", "gap", "terminal"}) {
		t.Fatalf("frames=%v requests=%d after=%d error=%v", kinds, f.requests, after, err)
	}
}

func TestUnavailableCaptureRejectsNonprogressingRangeWithoutInventingLoss(t *testing.T) {
	f := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
		page := streamPage(StateSucceeded, 1, 4, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte("already read"))})
		page.Execution.OutputUnavailable = true
		page.Output.HasMore = true
		return page
	}}
	after := uint64(1)
	err := readAgentStream(t.Context(), f, streamRecord(), &after, func(frame StreamFrame) error {
		if frame.Gap != nil || frame.Output != nil || frame.Kind == "terminal" {
			t.Fatalf("nonprogressing page consumed output or claimed loss: %+v", frame)
		}
		return nil
	})
	var failure *StreamError
	if !errors.As(err, &failure) || failure.Code != "invalid_range" || !failure.Retryable || f.requests != 1 || after != 1 {
		t.Fatalf("invalid range was not finite and retryable: requests=%d after=%d error=%v", f.requests, after, err)
	}
}
