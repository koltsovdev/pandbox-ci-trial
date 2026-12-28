package delivery

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

type readStep struct {
	after   uint64
	current conversation.Conversation
	events  []conversation.Event
}

type scriptedSource struct {
	t        *testing.T
	initial  conversation.Conversation
	steps    []readStep
	loads    int
	releases int
}

func (s *scriptedSource) Get(context.Context, string, string) (conversation.Conversation, error) {
	s.loads++
	return s.initial, nil
}

func (s *scriptedSource) Events(_ context.Context, owner, id string, after uint64, limit int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	s.t.Helper()
	if owner != "owner" || id != "room" || limit != batchSize || len(s.steps) == 0 {
		s.t.Fatalf("unexpected event read: owner=%q, id=%q, cursor=%d, limit=%d", owner, id, after, limit)
	}
	step := s.steps[0]
	s.steps = s.steps[1:]
	if after != step.after {
		s.t.Fatalf("event read from %d, want %d", after, step.after)
	}
	wake := make(chan struct{})
	close(wake)
	return step.events, wake, step.current, nil
}

func (s *scriptedSource) ReleaseWaiter(string, <-chan struct{}) { s.releases++ }

type checkpointMemory struct {
	state   Checkpoint
	commits []uint64
	cas     func(Checkpoint, uint64) (bool, error)
}

func (s *checkpointMemory) LoadCheckpoint(context.Context) (Checkpoint, error) { return s.state, nil }

func (s *checkpointMemory) CompareAndAdvance(_ context.Context, expected Checkpoint, seq uint64) (bool, error) {
	if s.cas != nil {
		return s.cas(expected, seq)
	}
	return s.commit(expected, seq), nil
}

func (s *checkpointMemory) commit(expected Checkpoint, seq uint64) bool {
	if expected != s.state || (expected.Seeded && seq <= expected.Seq) {
		return false
	}
	s.state.Seeded, s.state.Seq = true, seq
	s.commits = append(s.commits, seq)
	return true
}

type recordingSink struct {
	delivered []string
	event     func(conversation.Event) Result
	gap       func(Gap) Result
	notice    func(uint64) Result
	deferred  func(uint64, error)
}

type shutdownTestSink struct {
	recordingSink
	send func(context.Context, conversation.Event) Result
}

func (s *shutdownTestSink) SendEvent(ctx context.Context, _ conversation.Conversation, event conversation.Event) Result {
	return s.send(ctx, event)
}

func (s *recordingSink) SendEvent(_ context.Context, _ conversation.Conversation, event conversation.Event) Result {
	s.delivered = append(s.delivered, fmt.Sprintf("%s:%d", event.Type, event.Seq))
	if s.event != nil {
		return s.event(event)
	}
	return Result{Outcome: Delivered}
}

func (s *recordingSink) SendGap(_ context.Context, _ conversation.Conversation, gap Gap) Result {
	s.delivered = append(s.delivered, fmt.Sprintf("gap:%d-%d", gap.From, gap.Through))
	if s.gap != nil {
		return s.gap(gap)
	}
	return Result{Outcome: Delivered}
}

func (s *recordingSink) SendRefusalNotice(_ context.Context, _ conversation.Conversation, seq uint64) Result {
	s.delivered = append(s.delivered, fmt.Sprintf("refusal:%d", seq))
	return s.notice(seq)
}

func (s *recordingSink) NotifyDeferred(_ context.Context, seq uint64, err error) {
	s.deferred(seq, err)
}

func testReader(source *scriptedSource, store *checkpointMemory, sink Sink) Reader {
	return Reader{OwnerID: "owner", ConversationID: "room", Source: source, Checkpoints: store, Sink: sink}
}

func testConversation(seq, unpublished uint64, status conversation.Status) conversation.Conversation {
	return conversation.Conversation{ID: "room", EventSeq: seq, Unpublished: unpublished, Status: status}
}

func testEvent(seq uint64, kind string) conversation.Event {
	return conversation.Event{ConversationID: "room", Seq: seq, Type: kind}
}

func TestReaderSeedsFromStateButResumesFromStoredCheckpoint(t *testing.T) {
	start := testConversation(12, 2, conversation.StatusActive)
	finished := testConversation(13, 0, conversation.StatusStopped)
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("seeded=%t", existing), func(t *testing.T) {
			store := &checkpointMemory{state: Checkpoint{Generation: "generation"}}
			source := &scriptedSource{t: t, initial: start}
			want := []string{"agent.text:13"}
			if existing {
				store.state.Seeded, store.state.Seq = true, 10
				source.steps = []readStep{
					{after: 10, current: start},
					{after: 10, current: finished, events: []conversation.Event{testEvent(11, conversation.EventAgentText), testEvent(12, conversation.EventAgentText)}},
				}
				want = append([]string{"agent.text:11", "agent.text:12"}, want...)
			}
			source.steps = append(source.steps,
				readStep{after: 12, current: finished, events: []conversation.Event{testEvent(13, conversation.EventAgentText)}},
				readStep{after: 13, current: finished})
			wantReleases := len(source.steps)
			sink := &recordingSink{}
			if err := testReader(source, store, sink).Run(t.Context(), store.state); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(sink.delivered, want) || store.state.Seq != 13 {
				t.Fatalf("delivery=%v, checkpoint=%+v", sink.delivered, store.state)
			}
			if existing && source.loads != 0 || !existing && (source.loads != 1 || store.commits[0] != 12) {
				t.Fatalf("bootstrap reads=%d, commits=%v", source.loads, store.commits)
			}
			if len(source.steps) != 0 || source.releases != wantReleases {
				t.Fatalf("unspent reads=%d, released waiters=%d", len(source.steps), source.releases)
			}
		})
	}
}

func TestReaderCompletesTerminalAfterRetainedAndUnpublishedTail(t *testing.T) {
	store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seq: 2, Seeded: true}}
	pending := testConversation(10, 1, conversation.StatusStopped)
	done := testConversation(10, 0, conversation.StatusStopped)
	source := &scriptedSource{t: t, steps: []readStep{
		{after: 2, current: pending, events: []conversation.Event{
			testEvent(5, conversation.EventAgentText), testEvent(6, conversation.EventAgentOutputGap),
		}},
		{after: 6, current: pending},
		{after: 9, current: done, events: []conversation.Event{testEvent(10, conversation.EventAgentText)}},
		{after: 10, current: done},
	}}
	sink := &recordingSink{}
	if err := testReader(source, store, sink).Run(t.Context(), store.state); err != nil {
		t.Fatal(err)
	}
	want := []string{"gap:3-4", "agent.text:5", "agent.output_gap:6", "gap:7-9", "agent.text:10"}
	if !reflect.DeepEqual(sink.delivered, want) || !reflect.DeepEqual(store.commits, []uint64{4, 5, 6, 9, 10}) || source.releases != 4 {
		t.Fatalf("delivery=%v, commits=%v, released waiters=%d", sink.delivered, store.commits, source.releases)
	}
}

func TestReaderKeepsCursorBeforeUnconfirmedGap(t *testing.T) {
	store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seeded: true}}
	current := testConversation(3, 0, conversation.StatusStopped)
	source := &scriptedSource{t: t, steps: []readStep{
		{after: 0, current: current, events: []conversation.Event{testEvent(3, conversation.EventAgentText)}},
	}}
	sink := &recordingSink{gap: func(Gap) Result { return Result{Outcome: Unconfirmed} }}
	var blocked *Blocked
	err := testReader(source, store, sink).Run(t.Context(), store.state)
	if !errors.As(err, &blocked) || blocked.Seq != 2 || !reflect.DeepEqual(sink.delivered, []string{"gap:1-2"}) || store.state.Seq != 0 {
		t.Fatalf("error=%v, delivery=%v, checkpoint=%+v", err, sink.delivered, store.state)
	}
}

func TestReaderSettlesPermanentRefusalOnlyAfterConfirmedNotice(t *testing.T) {
	for _, test := range []struct {
		name       string
		first      Result
		notice     Result
		wantNotice bool
	}{
		{"confirmed notice", Result{Outcome: Refused, Permanent: true}, Result{Outcome: Delivered}, true},
		{"refused notice", Result{Outcome: Refused, Permanent: true}, Result{Outcome: Refused, Permanent: true}, true},
		{"unconfirmed notice", Result{Outcome: Refused, Permanent: true}, Result{Outcome: Unconfirmed}, true},
		{"unclassified refusal", Result{Outcome: Refused}, Result{}, false},
		{"ambiguous event", Result{Outcome: Unconfirmed, Permanent: true}, Result{}, false},
		{"unsupported event", Result{Outcome: Refused, Permanent: true, Err: ErrUnsupported}, Result{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seq: 2, Seeded: true}}
			current := testConversation(4, 0, conversation.StatusStopped)
			source := &scriptedSource{t: t, steps: []readStep{
				{after: 2, current: current, events: []conversation.Event{testEvent(3, conversation.EventAgentText), testEvent(4, conversation.EventAgentText)}},
			}}
			sink := &recordingSink{event: func(event conversation.Event) Result {
				if event.Seq == 3 {
					return test.first
				}
				return Result{Outcome: Delivered}
			}}
			sink.notice = func(seq uint64) Result {
				if !test.wantNotice || seq != 3 || store.state.Seq != 2 {
					t.Fatalf("unexpected notice at %d with checkpoint %+v", seq, store.state)
				}
				return test.notice
			}
			wantWrites := []string{"agent.text:3"}
			if test.wantNotice {
				wantWrites = append(wantWrites, "refusal:3")
			}
			if test.notice.Outcome == Delivered {
				source.steps = append(source.steps, readStep{after: 4, current: current})
				wantWrites = append(wantWrites, "agent.text:4")
			}
			err := testReader(source, store, sink).Run(t.Context(), store.state)
			var blocked *Blocked
			if test.notice.Outcome == Delivered {
				if err != nil || !reflect.DeepEqual(store.commits, []uint64{3, 4}) {
					t.Fatalf("checkpoint commits=%v, error=%v", store.commits, err)
				}
			} else if !errors.As(err, &blocked) || blocked.Seq != 3 || store.state.Seq != 2 {
				t.Fatalf("checkpoint=%+v, error=%v", store.state, err)
			}
			if !reflect.DeepEqual(sink.delivered, wantWrites) {
				t.Fatalf("writes=%v, want %v", sink.delivered, wantWrites)
			}
		})
	}
}

func TestReaderResolvesCheckpointAckLossWithoutReplayingPost(t *testing.T) {
	store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seeded: true}}
	store.cas = func(expected Checkpoint, seq uint64) (bool, error) {
		if !store.commit(expected, seq) {
			t.Fatal("tried to commit a stale checkpoint")
		}
		return false, errors.New("write acknowledgement lost")
	}
	done := testConversation(2, 0, conversation.StatusStopped)
	source := &scriptedSource{t: t, steps: []readStep{
		{after: 0, current: done, events: []conversation.Event{testEvent(1, conversation.EventAgentText), testEvent(2, conversation.EventAgentText)}},
		{after: 2, current: done},
	}}
	sink := &recordingSink{}
	if err := testReader(source, store, sink).Run(t.Context(), store.state); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sink.delivered, []string{"agent.text:1", "agent.text:2"}) || len(store.commits) != 2 {
		t.Fatalf("delivery=%v, commits=%v", sink.delivered, store.commits)
	}
}

func TestReaderReportsOnlyVisibleDeliveryWhenCheckpointIsInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		outcome    Outcome
		permanent  bool
		visible    bool
	}{
		{"event", conversation.EventAgentText, Delivered, false, true},
		{"output gap event", conversation.EventAgentOutputGap, Delivered, false, true},
		{"retention gap notice", "retention_gap", Delivered, false, true},
		{"permanent refusal notice", conversation.EventAgentText, Refused, true, true},
		{"ignored", conversation.EventAgentTool, Ignored, false, false},
		{"skipped", conversation.EventAgentFileExport, Skipped, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seeded: true}}
			store.cas = func(_ Checkpoint, seq uint64) (bool, error) {
				if seq != 1 {
					t.Fatalf("commit sequence = %d, want 1", seq)
				}
				cancel()
				return false, ctx.Err()
			}
			step := readStep{current: testConversation(1, 0, conversation.StatusStopped)}
			if tc.kind != "retention_gap" {
				step.events = []conversation.Event{testEvent(1, tc.kind)}
			}
			source := &scriptedSource{t: t, steps: []readStep{step}}
			sink := &recordingSink{
				event: func(conversation.Event) Result {
					return Result{Outcome: tc.outcome, Permanent: tc.permanent, PartiallyDelivered: tc.permanent}
				},
				notice: func(uint64) Result { return Result{Outcome: Delivered} },
			}
			err := testReader(source, store, sink).Run(ctx, store.state)
			var blocked *Blocked
			if !errors.Is(err, context.Canceled) || errors.As(err, &blocked) != tc.visible || store.state.Seq != 0 {
				t.Fatalf("interrupt result=%v, block=%+v, checkpoint=%+v", err, blocked, store.state)
			}
			if tc.visible && (blocked.Seq != 1 || blocked.Kind != tc.kind || blocked.Outcome != Delivered || blocked.PartiallyDelivered != tc.permanent) {
				t.Fatalf("incorrect acknowledged delivery: %+v", blocked)
			}
		})
	}
}

func TestReaderSettlesOnlyItsAdmittedEventDuringShutdown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stuck bool
		want  uint64
	}{
		{name: "provider acknowledges", want: 1},
		{name: "provider stays unavailable", stuck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seeded: true}}
				source := &scriptedSource{t: t, steps: []readStep{{
					current: testConversation(2, 0, conversation.StatusStopped),
					events:  []conversation.Event{testEvent(1, "agent.text"), testEvent(2, "agent.text")},
				}}}
				ctx, stop := WithShutdownDrain(t.Context())
				defer stop()
				sink := &shutdownTestSink{send: func(admitted context.Context, event conversation.Event) Result {
					if event.Seq != 1 {
						t.Fatalf("shutdown admitted another event: %d", event.Seq)
					}
					stop()
					if tc.stuck {
						started := time.Now()
						<-admitted.Done()
						if elapsed := time.Since(started); elapsed != shutdownDrainBudget {
							t.Fatalf("shutdown drain ran for %s", elapsed)
						}
						return Result{Outcome: Unconfirmed, Err: admitted.Err()}
					}
					time.Sleep(time.Second)
					if err := admitted.Err(); err != nil {
						t.Fatalf("shutdown canceled the current acknowledgement: %v", err)
					}
					return Result{Outcome: Delivered}
				}}
				if err := testReader(source, store, sink).Run(ctx, store.state); !errors.Is(err, context.Canceled) {
					t.Fatalf("reader shutdown result: %v", err)
				}
				if store.state.Seq != tc.want {
					t.Fatalf("checkpoint = %d, want %d", store.state.Seq, tc.want)
				}
			})
		})
	}
}

func TestReaderStopsWhenCheckpointBelongsToReplacementLink(t *testing.T) {
	store := &checkpointMemory{state: Checkpoint{Generation: "original", Seeded: true}}
	current := testConversation(2, 0, conversation.StatusActive)
	source := &scriptedSource{t: t, steps: []readStep{
		{after: 0, current: current, events: []conversation.Event{testEvent(1, conversation.EventAgentText), testEvent(2, conversation.EventAgentText)}},
	}}
	sink := &recordingSink{event: func(conversation.Event) Result {
		store.state = Checkpoint{Generation: "replacement"}
		return Result{Outcome: Delivered}
	}}
	err := testReader(source, store, sink).Run(t.Context(), store.state)
	var blocked *Blocked
	if !errors.Is(err, ErrLinkChanged) || errors.As(err, &blocked) || len(sink.delivered) != 1 || len(store.commits) != 0 || source.releases != 1 {
		t.Fatalf("error=%v, delivery=%v, commits=%v, released waiters=%d", err, sink.delivered, store.commits, source.releases)
	}
}

func TestReaderHoldsReservedFileEventForAnAdapterThatCanDeliverIt(t *testing.T) {
	store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seeded: true}}
	current := testConversation(2, 0, conversation.StatusStopped)
	file := testEvent(1, conversation.EventAgentFileExport)
	file.FileExport = &conversation.FileExportRef{RelativePath: "private"}
	source := &scriptedSource{t: t, steps: []readStep{
		{after: 0, current: current, events: []conversation.Event{file, testEvent(2, conversation.EventAgentText)}},
	}}
	sink := &recordingSink{event: func(conversation.Event) Result { return Result{Outcome: Ignored} }}
	var blocked *Blocked
	err := testReader(source, store, sink).Run(t.Context(), store.state)
	if !errors.As(err, &blocked) || !errors.Is(err, ErrUnsupported) || blocked.Seq != 1 || store.state.Seq != 0 ||
		!reflect.DeepEqual(sink.delivered, []string{"agent.file.export:1"}) {
		t.Fatalf("error=%v, checkpoint=%+v, delivery=%v", err, store.state, sink.delivered)
	}

	source = &scriptedSource{t: t, steps: []readStep{
		{after: 0, current: current, events: []conversation.Event{file, testEvent(2, conversation.EventAgentText)}},
		{after: 2, current: current},
	}}
	sink = &recordingSink{event: func(event conversation.Event) Result {
		if event.Type == conversation.EventAgentFileExport && (event.FileExport == nil || event.FileExport.RelativePath != "private") {
			t.Error("the resumed sink did not receive the private reference")
		}
		return Result{Outcome: Delivered}
	}}
	if err := testReader(source, store, sink).Run(t.Context(), store.state); err != nil || store.state.Seq != 2 ||
		!reflect.DeepEqual(sink.delivered, []string{"agent.file.export:1", "agent.text:2"}) {
		t.Fatalf("resumed delivery=%v, checkpoint=%+v, error=%v", sink.delivered, store.state, err)
	}
}

func TestReaderPassesAWebOnlyFileWithoutTheSink(t *testing.T) {
	webOnly := &conversation.FileExportRef{SessionID: "workspace", RelativePath: "private"}
	partial := &conversation.FileExportRef{SessionID: "workspace", RelativePath: "private", Provider: "provider"}
	for _, tc := range []struct {
		name string
		ref  *conversation.FileExportRef
		want []string
	}{
		{"web only", webOnly, []string{"agent.text:2"}},
		{"no reference", nil, []string{"agent.file.export:1"}},
		{"partial destination", partial, []string{"agent.file.export:1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seeded: true}}
			current := testConversation(2, 0, conversation.StatusStopped)
			file := testEvent(1, conversation.EventAgentFileExport)
			file.FileExport = tc.ref
			source := &scriptedSource{t: t, steps: []readStep{
				{after: 0, current: current, events: []conversation.Event{file, testEvent(2, conversation.EventAgentText)}},
				{after: 2, current: current},
			}}
			sink := &recordingSink{event: func(event conversation.Event) Result {
				if event.Type == conversation.EventAgentFileExport {
					return Result{Outcome: Refused, Err: ErrUnsupported}
				}
				return Result{Outcome: Delivered}
			}}
			err := testReader(source, store, sink).Run(t.Context(), store.state)
			if !reflect.DeepEqual(sink.delivered, tc.want) {
				t.Fatalf("delivery=%v, want %v", sink.delivered, tc.want)
			}
			if tc.ref == webOnly {
				if err != nil || store.state.Seq != 2 {
					t.Fatalf("error=%v, checkpoint=%+v", err, store.state)
				}
			} else if !errors.Is(err, ErrUnsupported) || store.state.Seq != 0 {
				t.Fatalf("unproven destination: error=%v, checkpoint=%+v", err, store.state)
			}
		})
	}
}

func TestReaderUsesWholeMultipartOutcomeFromSinksWithDifferentRetryGuarantees(t *testing.T) {
	for _, retrySafe := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry-safe=%t", retrySafe), func(t *testing.T) {
			store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seeded: true}}
			current := testConversation(2, 0, conversation.StatusStopped)
			source := &scriptedSource{t: t, steps: []readStep{
				{after: 0, current: current, events: []conversation.Event{testEvent(1, conversation.EventAgentText), testEvent(2, conversation.EventAgentText)}},
			}}
			if retrySafe {
				source.steps = append(source.steps, readStep{after: 2, current: current})
			}
			var attempts []string
			sink := &recordingSink{event: func(event conversation.Event) Result {
				if event.Seq == 1 {
					attempts = append(attempts, "confirmed-part", "uncertain-part")
					if store.state.Seq != 0 {
						t.Errorf("multipart event prematurely committed: %+v", store.state)
					}
					if !retrySafe {
						return Result{Outcome: Unconfirmed}
					}
					attempts = append(attempts, "uncertain-part")
				}
				return Result{Outcome: Delivered}
			}}
			err := testReader(source, store, sink).Run(t.Context(), store.state)
			if retrySafe {
				want := []string{"confirmed-part", "uncertain-part", "uncertain-part"}
				if err != nil || !reflect.DeepEqual(attempts, want) || !reflect.DeepEqual(store.commits, []uint64{1, 2}) {
					t.Fatalf("error=%v, attempts=%v, checkpoint=%+v, commits=%v", err, attempts, store.state, store.commits)
				}
			} else {
				var blocked *Blocked
				want := []string{"confirmed-part", "uncertain-part"}
				if !errors.As(err, &blocked) || blocked.Outcome != Unconfirmed || !reflect.DeepEqual(attempts, want) || store.state.Seq != 0 || len(sink.delivered) != 1 {
					t.Fatalf("error=%v, attempts=%v, checkpoint=%+v, delivery=%v", err, attempts, store.state, sink.delivered)
				}
			}
		})
	}
}

func TestReaderWaitsOnceAndResumesDeferredFileWithoutSkipping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		finished := testConversation(2, 0, conversation.StatusStopped)
		source := &scriptedSource{t: t, steps: []readStep{
			{after: 0, current: finished, events: []conversation.Event{
				testEvent(1, conversation.EventAgentFileExport),
				testEvent(2, conversation.EventAgentText),
			}},
			{after: 2, current: finished},
		}}
		store := &checkpointMemory{state: Checkpoint{Generation: "generation", Seeded: true}}
		started := time.Now()
		var reads []time.Duration
		notices, deferrals := 0, 0
		readErr := errors.New("workspace is not ready")
		sink := &recordingSink{
			event: func(event conversation.Event) Result {
				if event.Seq != 1 {
					if store.state.Seq != 1 {
						t.Fatalf("response overtook its attachment: cursor=%d", store.state.Seq)
					}
					return Result{Outcome: Delivered}
				}
				if store.state.Seq != 0 {
					t.Fatalf("cursor advanced before the attachment was confirmed")
				}
				reads = append(reads, time.Since(started))
				if len(reads) <= deferredReadAttempts+1 {
					return Result{Outcome: Deferred, Err: readErr}
				}
				return Result{Outcome: Delivered}
			},
			deferred: func(seq uint64, err error) {
				notices++
				if seq != 1 || err != readErr || store.state.Seq != 0 || len(reads) != deferredReadAttempts {
					t.Fatalf("waiting notice seq=%d err=%v cursor=%d attempts=%d", seq, err, store.state.Seq, len(reads))
				}
			},
		}
		reader := testReader(source, store, sink)
		reader.OnDeferred = func(blocked *Blocked) {
			deferrals++
			if blocked.Seq != 1 || blocked.Err != readErr || len(reads) != 1 {
				t.Fatalf("deferral arrived after the first pending file: %+v, attempts=%d", blocked, len(reads))
			}
		}
		if err := reader.Run(t.Context(), store.state); err != nil {
			t.Fatal(err)
		}
		if want := []time.Duration{0, time.Second, 3 * time.Second, 33 * time.Second, 63 * time.Second}; !reflect.DeepEqual(reads, want) {
			t.Fatalf("read times = %v, want %v", reads, want)
		}
		if want := []uint64{1, 2}; notices != 1 || deferrals != 1 || !reflect.DeepEqual(store.commits, want) {
			t.Fatalf("waiting notices = %d, commits = %v, want once and %v", notices, store.commits, want)
		}
	})
}
