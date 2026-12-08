package conversation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestMessengerSendBoundBeforeRecipientNarrowsSurvivesFailedRepair(t *testing.T) {
	rs := newRooms(t)
	sender := rs.open(scopedRoomRequest("sender", "99", session.MessengerAll))
	recipient := rs.open(scopedRoomRequest("recipient", "42", session.MessengerAll))
	sender.start()
	execution := sender.executionOf(Primary)
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(_ session.Record, to session.MessengerMode) (bool, error) {
		if to == session.MessengerProject {
			return true, errors.New("acknowledgement lost")
		}
		return false, errors.New("cannot repair")
	}
	rs.sandboxes.mu.Unlock()

	runner := recipient.runner()
	entered, release, patched := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		patched <- runner.call(context.Background(), func() error {
			close(entered)
			<-release
			_, err := runner.changeMessenger(session.MessengerProject, session.MessengerAll)
			return err
		})
	}()
	<-entered
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	sender.executions.sendToSandbox(execution, "bound", recipient.name(), "bound before narrowing")
	sender.eventually("bound to the recipient", func() bool { return len(sender.stored().OutsideSends) == 1 })
	bound := sender.stored().OutsideSends[0]
	rs.fault(func(_ *memoryRepository, f *fakeExecutions) { f.capabilityErrs = 1 << 30 })
	close(release)
	if err := <-patched; !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("narrowing = %v", err)
	}
	if sent := sender.reply(execution, "bound"); !sent.OK || sent.MessageID != bound.MessageID {
		t.Fatalf("the stored binding was lost: %+v", sent)
	}
	recipient.deliveredCount(1)
	if got := recipient.eventsOf(EventSandboxMessage); len(got) != 1 || got[0].Data["message_id"] != bound.MessageID {
		t.Fatalf("the recipient did not deliver the earlier binding once: %+v", got)
	}
	if stored := recipient.stored(); stored.messengerProjection() != (messengerProjection{}) {
		t.Fatalf("a hand-over repaired the projection: %+v", stored.messengerProjection())
	}
	if sent := sender.sendTo("fresh", recipient.name(), "new request"); sent.OK || sent.Code != "unknown_sandbox" {
		t.Fatalf("new binding while the recipient narrows = %+v", sent)
	}
}

func TestAmbiguousWideningCannotOverrideAConfirmedProjectNoop(t *testing.T) {
	for _, tc := range []struct {
		name      string
		restart   bool
		oldWriter bool
	}{
		{"live runner", false, false},
		{"restart with matching Project", true, false},
		{"old writer erased the scope", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertDelayedWideningFenced(t, tc.restart, tc.oldWriter)
		})
	}
}

func assertDelayedWideningFenced(t *testing.T, restart, oldWriter bool) {
	t.Helper()
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerProject))
	var delayedRevision int64
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(record session.Record, to session.MessengerMode) (bool, error) {
		if to == session.MessengerAll {
			delayedRevision = record.ViewRevision
			return false, errors.New("write still in progress")
		}
		return true, nil
	}
	rs.sandboxes.mu.Unlock()
	if _, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("widening = %v", err)
	}
	if before := room.stored().messengerProjection(); before != projectMessenger(session.MessengerProject, true) {
		t.Fatalf("projection during widening = %+v", before)
	}
	if restart {
		rs.restart(func() {
			if !oldWriter {
				return
			}
			rs.fault(func(m *memoryRepository, _ *fakeExecutions) {
				legacy := m.pairs[room.pair.ID]
				legacy.MessengerScope = ""
				m.pairs[room.pair.ID] = legacy
			})
		})
	}
	if got := room.get().messengerProjection(); got != projectMessenger(session.MessengerProject, true) {
		t.Fatalf("widening did not apply, want Project: %+v", got)
	}
	if got, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); err != nil || got != (MessengerChangeResult{Mode: session.MessengerProject}) {
		t.Fatalf("Project no-op = %+v, %v", got, err)
	}
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = nil
	rs.sandboxes.mu.Unlock()
	if late, err := rs.sandboxes.ChangeMessenger(t.Context(), "owner", room.pair.SessionID, session.MessengerProject, session.MessengerAll, delayedRevision); err != nil || late {
		t.Fatalf("late widening = %v, %v", late, err)
	}
	rs.restart(nil)
	wantEvents := 0
	if oldWriter {
		wantEvents = 1 // publishes the erased Project projection once
	}
	if got := room.get().messengerProjection(); got != projectMessenger(session.MessengerProject, true) || len(messengerChanges(room)) != wantEvents {
		t.Fatalf("after restart = %+v, events %v", got, messengerChanges(room))
	}
}

func TestMessengerReadbackRefusesUnconfirmedProjectionEvenWithoutRunner(t *testing.T) {
	for _, tc := range []struct{ from, to session.MessengerMode }{
		{session.MessengerAll, session.MessengerProject},
		{session.MessengerProject, session.MessengerAll},
	} {
		t.Run(string(tc.to), func(t *testing.T) {
			rs := newRooms(t)
			request := scopedRoomRequest("switch", "42", tc.from)
			room := rs.open(request)
			rs.sandboxes.mu.Lock()
			rs.sandboxes.messengerWrite = func(record session.Record, to session.MessengerMode) (bool, error) {
				if record.MessengerMode() == to {
					return true, nil
				}
				return true, errors.New("acknowledgement lost")
			}
			rs.sandboxes.mu.Unlock()
			if _, err := room.changeMessenger(tc.to, tc.from); !errors.Is(err, ErrUnconfirmed) {
				t.Fatalf("switch = %v", err)
			}
			rs.fault(func(_ *memoryRepository, f *fakeExecutions) { f.capabilityErrs = 1 << 30 })
			reader := rs.newService() // no runner, direct fallback to the store
			t.Cleanup(reader.Close)
			for _, service := range []*Service{rs.service, reader} {
				if got, err := service.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
					t.Fatalf("GET during repair = %+v, %v", got.messengerProjection(), err)
				}
				if got, err := service.Create(t.Context(), request); !errors.Is(err, ErrUnconfirmed) {
					t.Fatalf("replay create during repair = %+v, %v", got.messengerProjection(), err)
				}
			}
			rs.fault(func(_ *memoryRepository, f *fakeExecutions) { f.capabilityErrs = 0 })
			if got := room.get().messengerProjection(); got != projectMessenger(tc.to, true) || !slices.Equal(messengerChanges(room), []session.MessengerMode{tc.to}) {
				t.Fatalf("repair = %+v, events %v", got, messengerChanges(room))
			}
		})
	}
}

type lateMessengerWidening struct {
	*fakeSandboxes
	revision int64
	once     sync.Once
	applied  chan error
}

func (w *lateMessengerWidening) ChangeMessenger(ctx context.Context, owner, id string, from, to session.MessengerMode, revision int64) (bool, error) {
	if from == session.MessengerProject && to == from {
		var failure error
		w.once.Do(func() {
			if revision != w.revision {
				failure = fmt.Errorf("fence compared revision %d, want %d", revision, w.revision)
			} else if applied, err := w.fakeSandboxes.ChangeMessenger(ctx, owner, id, from, session.MessengerAll, w.revision); !applied || err != nil {
				failure = fmt.Errorf("late widening = %v, %v", applied, err)
			}
			w.applied <- failure
		})
		if failure != nil {
			return false, failure
		}
	}
	return w.fakeSandboxes.ChangeMessenger(ctx, owner, id, from, to, revision)
}

func TestMessengerRecoveryConfirmsTheWideningThatBeatsTheFence(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerProject))
	late := &lateMessengerWidening{fakeSandboxes: rs.sandboxes, applied: make(chan error, 1)}
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(record session.Record, _ session.MessengerMode) (bool, error) {
		late.revision = record.ViewRevision
		return false, errors.New("widening still in progress")
	}
	rs.sandboxes.mu.Unlock()
	if _, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("widening = %v", err)
	}
	rs.service.Close()
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = nil
	rs.sandboxes.mu.Unlock()
	reader := rs.newService()
	t.Cleanup(reader.Close)
	reader.sandboxes = late
	room.service = reader
	if err := reader.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	room.onRunner(func(*runner) {}) // the startup fence already tried its CAS
	select {
	case err := <-late.applied:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("matching Project was accepted without a recovery fence")
	}
	if got := room.stored().messengerProjection().mode(); got != session.MessengerProject || len(messengerChanges(room)) != 0 {
		t.Fatalf("the losing fence published a change: %s, %v", got, messengerChanges(room))
	}
	if got := room.get().messengerProjection().mode(); got != session.MessengerAll {
		t.Fatalf("repair after the revision miss = %s", got)
	}
	if result, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); err != nil || result != (MessengerChangeResult{Mode: session.MessengerAll}) {
		t.Fatalf("repeat = %+v, %v", result, err)
	}
	if got := messengerChanges(room); !slices.Equal(got, []session.MessengerMode{session.MessengerAll}) {
		t.Fatalf("recorded switches = %v", got)
	}
}

func TestMessengerFenceLostAcknowledgementKeepsPositionUnverified(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerProject))
	var delayedRevision int64
	fenceWrites := 0
	acknowledge := false
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(record session.Record, to session.MessengerMode) (bool, error) {
		if to == session.MessengerAll {
			delayedRevision = record.ViewRevision
			return false, errors.New("widening still in progress")
		}
		fenceWrites++
		if !acknowledge {
			return true, errors.New("fence acknowledgement lost")
		}
		return true, nil
	}
	rs.sandboxes.mu.Unlock()
	if _, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("widening = %v", err)
	}
	rs.restart(nil)
	if _, err := room.service.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("GET after an unconfirmed fence = %v", err)
	}
	if _, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); !errors.Is(err, ErrUnconfirmed) || len(messengerChanges(room)) != 0 {
		t.Fatalf("no-op after an unconfirmed fence = %v, events %v", err, messengerChanges(room))
	}
	// A known Project capability is enough to start with tools even while
	// reads and new admissions still await the position fence.
	if _, err := room.send("wake", Primary, "known tools before the fence"); err != nil {
		t.Fatal(err)
	}
	room.deliveredCount(1)
	if process := room.executions.process(room.stored().View(Primary).ExecutionID).record; process.PeerKey == "" {
		t.Fatal("starting from a known Project projection lost its Messenger tools")
	}
	if list := room.listed("unconfirmed-fence"); list.OK || list.Code != "store_unavailable" {
		t.Fatalf("list after an unconfirmed fence = %+v", list)
	}
	rs.sandboxes.mu.Lock()
	acknowledge = true
	before := fenceWrites
	rs.sandboxes.mu.Unlock()
	for range 2 {
		if got := room.get().messengerProjection().mode(); got != session.MessengerProject {
			t.Fatalf("confirmed position = %s", got)
		}
		if result, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); err != nil || result.Changed {
			t.Fatalf("confirmed Project no-op = %+v, %v", result, err)
		}
	}
	rs.sandboxes.mu.Lock()
	after := fenceWrites
	rs.sandboxes.messengerWrite = nil
	rs.sandboxes.mu.Unlock()
	if after != before+1 {
		t.Fatalf("stable Project after the fence wrote %d times, want 1", after-before)
	}
	if late, err := rs.sandboxes.ChangeMessenger(t.Context(), "owner", room.pair.SessionID, session.MessengerProject, session.MessengerAll, delayedRevision); late || err != nil {
		t.Fatalf("old widening crossed the fence: %v, %v", late, err)
	}
}

func TestConfirmedMessengerFenceSurvivesAnUnconfirmedProjectionSave(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    session.MessengerMode
		restart bool
		events  []session.MessengerMode
	}{
		{"restore erased Project on recovery", session.MessengerProject, true, []session.MessengerMode{session.MessengerProject}},
		{"restore All after a refused narrowing", session.MessengerAll, false, nil},
	} {
		for _, lostAck := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lost_ack=%v", tc.name, lostAck), func(t *testing.T) {
				rs := newRooms(t)
				room := rs.open(scopedRoomRequest("switch", "42", tc.mode))
				room.eventually("create snapshot settled", func() bool { return room.stored().ConfigurationRecorded })
				fences := 0
				rs.sandboxes.mu.Lock()
				rs.sandboxes.messengerWrite = func(record session.Record, to session.MessengerMode) (bool, error) {
					if to != record.MessengerMode() {
						return false, errors.New("narrowing refused")
					}
					fences++
					return fences == 1, nil // only the first fence can succeed
				}
				rs.sandboxes.mu.Unlock()
				failProjectionSave := func() {
					rs.fault(func(m *memoryRepository, _ *fakeExecutions) {
						if tc.restart {
							stored := m.pairs[room.pair.ID]
							stored.MessengerScope = ""
							m.pairs[room.pair.ID] = stored
						}
						if lostAck {
							m.lostAcks = 1
						} else {
							m.failReplaces = 1
						}
					})
				}
				if tc.restart {
					rs.restart(failProjectionSave)
				} else {
					if _, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); !errors.Is(err, ErrUnconfirmed) {
						t.Fatalf("narrowing = %v", err)
					}
					failProjectionSave()
					if _, err := room.service.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
						t.Fatalf("first projection save = %v", err)
					}
				}
				room.onRunner(func(*runner) {}) // the first repair has returned
				rs.sandboxes.mu.Lock()
				record := rs.sandboxes.records[room.pair.SessionID]
				record.ViewRevision++ // an unrelated sandbox update preserves the fence
				rs.sandboxes.records[room.pair.SessionID] = record
				rs.sandboxes.mu.Unlock()
				if got := room.get().messengerProjection().mode(); got != tc.mode {
					t.Fatalf("confirmed position = %s, want %s", got, tc.mode)
				}
				rs.sandboxes.mu.Lock()
				calls := fences
				rs.sandboxes.mu.Unlock()
				if got := messengerChanges(room); calls != 1 || !slices.Equal(got, tc.events) {
					t.Fatalf("fences = %d, switches = %v, want 1 and %v", calls, got, tc.events)
				}
			})
		}
	}
}

func TestMessengerRecoveryDoesNotReuseAFenceFromAnEarlierSwitch(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerProject))
	fences := 0
	var delayedRevision int64
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(record session.Record, to session.MessengerMode) (bool, error) {
		if to == session.MessengerProject {
			fences++
			return true, nil
		}
		delayedRevision = record.ViewRevision
		return false, errors.New("widening still in progress")
	}
	rs.sandboxes.mu.Unlock()

	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); !errors.Is(err, ErrUnconfirmed) {
			t.Fatalf("widening %d = %v", attempt, err)
		}
		if got := room.get().messengerProjection().mode(); got != session.MessengerProject {
			t.Fatalf("position after attempt %d = %s", attempt, got)
		}
	}
	rs.sandboxes.mu.Lock()
	count, revision := fences, delayedRevision
	rs.sandboxes.messengerWrite = nil
	rs.sandboxes.mu.Unlock()
	if late, err := rs.sandboxes.ChangeMessenger(t.Context(), "owner", room.pair.SessionID, session.MessengerProject, session.MessengerAll, revision); late || err != nil || count != 2 {
		t.Fatalf("fences = %d, late widening after the second repair = %v, %v", count, late, err)
	}
	if got := messengerChanges(room); len(got) != 0 {
		t.Fatalf("aborted attempts recorded changes: %v", got)
	}
}

func TestMatchingProjectAdmitsSameRepositoryWhileDestinationFenceIsUnconfirmed(t *testing.T) {
	rs := newRooms(t)
	sender := rs.open(scopedRoomRequest("sender", "42", session.MessengerAll))
	recipient := rs.open(scopedRoomRequest("destination", "42", session.MessengerProject))
	other := rs.open(scopedRoomRequest("other", "99", session.MessengerAll))
	sender.start()
	other.start()
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(record session.Record, _ session.MessengerMode) (bool, error) {
		if record.ID == recipient.pair.SessionID {
			return false, errors.New("sandbox write unconfirmed")
		}
		return true, nil
	}
	rs.sandboxes.mu.Unlock()
	if _, err := recipient.changeMessenger(session.MessengerAll, session.MessengerProject); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("widening = %v", err)
	}
	rs.restart(nil)
	if _, err := recipient.service.Get(t.Context(), "owner", recipient.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("destination after the unconfirmed recovery fence = %v", err)
	}
	sender.assertMessengerList("same-repository", other.name(), recipient.name())
	other.assertMessengerList("different-repository", sender.name())
	if reply := other.sendTo("outside-project", recipient.name(), "from another repository"); reply.OK || reply.Code != "unknown_sandbox" {
		t.Fatalf("binding from another repository = %+v", reply)
	}
	reply := sender.sendTo("in-project", recipient.name(), "same repository before the fence is confirmed")
	if !reply.OK {
		t.Fatalf("binding within Project = %+v", reply)
	}
	recipient.deliveredCount(1)
	if got := recipient.eventsOf(EventSandboxMessage); len(got) != 1 || got[0].Data["message_id"] != reply.MessageID {
		t.Fatalf("destination events = %v", got)
	}
	if _, err := recipient.service.Get(t.Context(), "owner", recipient.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("destination GET after admission = %v", err)
	}
	if list := recipient.listed("destination-outgoing"); list.OK || list.Code != "store_unavailable" {
		t.Fatalf("destination outgoing list before confirmation = %+v", list)
	}
}

func TestSavedStopIsReadableWhileMessengerPositionIsUnverified(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerProject))
	room.start()
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(session.Record, session.MessengerMode) (bool, error) {
		return false, errors.New("sandbox write unconfirmed")
	}
	rs.sandboxes.mu.Unlock()
	rs.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failCancels = 1 << 30 })
	if _, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("widening = %v", err)
	}
	if _, err := room.service.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("GET before Stop = %v", err)
	}
	rs.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplaces = 1 })
	if _, err := room.service.Stop(t.Context(), "owner", room.pair.ID); err == nil {
		t.Fatal("stop intent save should fail once")
	}
	if _, err := room.service.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("GET with a memory-only stop = %v", err)
	}
	if _, err := room.service.Stop(t.Context(), "owner", room.pair.ID); err != nil {
		t.Fatal(err)
	}
	if stored := room.stored(); stored.StopStatus == "" || stored.Status != StatusActive {
		t.Fatalf("stop intent was not saved while cancellation waits: %s, %s", stored.Status, stored.StopStatus)
	}
	reader := rs.newService()
	t.Cleanup(reader.Close)
	for _, service := range []*Service{room.service, reader} {
		got, err := service.Get(t.Context(), "owner", room.pair.ID)
		if err != nil || got.PublicStatus() != "stopping" || got.SessionID != room.pair.SessionID {
			t.Fatalf("GET while stopping = %s, session %q, %v", got.PublicStatus(), got.SessionID, err)
		}
	}
}

func TestCommittedNarrowingDoesNotNeedAnotherSandboxCAS(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerAll))
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(record session.Record, to session.MessengerMode) (bool, error) {
		if record.MessengerMode() == to {
			return false, nil // another session writer invalidated a redundant comparison
		}
		return true, errors.New("acknowledgement lost")
	}
	rs.sandboxes.mu.Unlock()
	if _, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("narrowing = %v", err)
	}
	if got := room.get().messengerProjection(); got != projectMessenger(session.MessengerProject, true) || len(messengerChanges(room)) != 1 {
		t.Fatalf("repair = %+v, events %v", got, messengerChanges(room))
	}
}

func TestMessengerWideningPublishesItsSavedOutboxOnceAfterRestart(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerProject))
	room.eventually("create snapshot settled", func() bool { return room.stored().ConfigurationRecorded })
	rs.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.lostAcks = 1
		m.failEvent = func(e Event) bool {
			return e.Type == EventConversationStatus && e.Data["reason"] == "messenger_changed"
		}
	})
	if _, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("widening = %v", err)
	}
	if stored := room.stored(); stored.Messenger != MessengerOn || len(stored.Outbox) != 1 || len(messengerChanges(room)) != 0 {
		t.Fatalf("expected All and its pending event after the lost save reply: %+v, %v", stored.Outbox, messengerChanges(room))
	}
	rs.restart(func() {
		rs.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	})
	if result, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); err != nil || result != (MessengerChangeResult{Mode: session.MessengerAll}) {
		t.Fatalf("repeat = %+v, %v", result, err)
	}
	room.onRunner(func(r *runner) { r.housekeeping() })
	if got := messengerChanges(room); !slices.Equal(got, []session.MessengerMode{session.MessengerAll}) {
		t.Fatalf("recorded switches = %v", got)
	}
}

func TestRecoveredNarrowingWaitsForToolsBeforeStartingPrimary(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("project", "42", session.MessengerAll))
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(_ session.Record, _ session.MessengerMode) (bool, error) {
		return true, errors.New("narrowing acknowledgement lost")
	}
	rs.sandboxes.mu.Unlock()
	if _, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("narrowing = %v", err)
	}
	rs.restart(func() {
		rs.sandboxes.mu.Lock()
		defer rs.sandboxes.mu.Unlock()
		rs.sandboxes.messengerWrite = nil
		rs.sandboxes.getErr = errors.New("sandbox unreadable at startup")
	})
	accepted, err := room.send("wake", Primary, "after a committed narrowing")
	if err != nil || accepted.State != MessageAccepted || room.stored().View(Primary).Generation != 0 {
		t.Fatalf("input before capability verification = %+v, %v, primary %+v", accepted, err, room.stored().View(Primary))
	}
	if _, err := room.service.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("unconfirmed snapshot = %v", err)
	}
	rs.sandboxes.mu.Lock()
	rs.sandboxes.getErr = nil
	rs.sandboxes.mu.Unlock()
	room.onRunner(func(r *runner) { r.housekeeping() })
	room.deliveredCount(1)
	primary := room.stored().View(Primary)
	process := room.executions.process(primary.ExecutionID).record
	if primary.Generation != 1 || process.PeerKey == "" || argValue(process.Argv, "--mcp-config") == "" ||
		!strings.Contains(argValue(process.Argv, "--append-system-prompt"), "list_sandboxes") {
		t.Fatalf("recovered start lost its messenger: generation %d, process %+v", primary.Generation, process)
	}
	rs.fault(func(_ *memoryRepository, f *fakeExecutions) {
		if len(f.order) != 1 {
			t.Fatalf("create calls = %v", f.order)
		}
	})
	if got := messengerChanges(room); !slices.Equal(got, []session.MessengerMode{session.MessengerProject}) {
		t.Fatalf("committed narrowing events = %v", got)
	}
}

func TestMessengerAndSelectionUnconfirmedDoNotExposeTheStoredBlankProjection(t *testing.T) {
	rs := newRooms(t)
	request := scopedRoomRequest("project", "42", session.MessengerProject)
	request.Primary = AgentSpec{Kind: "codex", Model: catalogModel("codex"), Effort: "high"}
	room := rs.open(request)
	selection := selectionRequest(room, Primary)
	rs.restart(func() {
		rs.fault(func(m *memoryRepository, f *fakeExecutions) {
			old := m.pairs[room.pair.ID]
			old.MessengerScope = ""
			m.pairs[room.pair.ID] = old
			f.capabilityErrs = 1 << 30
			m.failReplace = func(c Conversation) bool { return c.View(Primary).Spec.Model == selection.Model }
		})
	})
	if _, err := room.service.ChangeParticipantSelection(t.Context(), selection); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("selection write = %v", err)
	}
	if got, err := room.service.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("GET with both writes uncertain = %+v, %v", got.messengerProjection(), err)
	}
	rs.fault(func(m *memoryRepository, f *fakeExecutions) {
		m.failReplace = nil
		f.capabilityErrs = 0
	})
	if got := room.get(); got.MessengerScope != "project" || got.View(Primary).Spec.Model != selection.Model {
		t.Fatalf("resolved snapshot = %+v, selection %+v", got.messengerProjection(), got.View(Primary).Spec)
	}
}

type selectionReadbackDeadlineKey struct{}

type selectionReadbackRepository struct {
	Repository
	bounded chan bool
}

func (r selectionReadbackRepository) ConversationByID(ctx context.Context, id string) (Conversation, error) {
	if ctx.Value(selectionReadbackDeadlineKey{}) != nil {
		deadline, ok := ctx.Deadline()
		r.bounded <- ok && time.Until(deadline) <= lookupTimeout
	}
	return r.Repository.ConversationByID(ctx, id)
}

func TestSelectionReadbackBoundsItsLookupWhileHoldingTheRunner(t *testing.T) {
	rs := newRooms(t)
	request := scopedRoomRequest("off", "", session.MessengerOff)
	request.Primary = AgentSpec{Kind: "codex", Model: catalogModel("codex"), Effort: "high"}
	room := rs.open(request)
	room.eventually("create snapshot settled", func() bool { return room.stored().ConfigurationRecorded })
	selection := selectionRequest(room, Primary)
	rs.service.Close()
	reader := rs.newService()
	t.Cleanup(reader.Close)
	bounded := make(chan bool, 1)
	reader.repository = selectionReadbackRepository{Repository: rs.repo, bounded: bounded}
	if err := reader.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	room.service = reader
	rs.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostAcks = 1 })
	if _, err := reader.ChangeParticipantSelection(t.Context(), selection); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("lost selection reply = %v", err)
	}
	ctx := context.WithValue(context.Background(), selectionReadbackDeadlineKey{}, true)
	got, err := reader.Get(ctx, "owner", room.pair.ID)
	if err != nil || got.View(Primary).Spec.Model != selection.Model {
		t.Fatalf("selection readback = %+v, %v", got.View(Primary).Spec, err)
	}
	select {
	case hasDeadline := <-bounded:
		if !hasDeadline {
			t.Fatal("selection readback held the runner without a lookup deadline")
		}
	default:
		t.Fatal("GET skipped selection readback")
	}
}

func TestOlderV1sErasedProjectProjectionCannotLoseToolsAtNextStart(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("project", "42", session.MessengerProject))
	rs.restart(func() {
		rs.fault(func(m *memoryRepository, f *fakeExecutions) {
			legacy := m.pairs[room.pair.ID]
			legacy.MessengerScope = ""
			m.pairs[room.pair.ID] = legacy
			f.capabilityErrs = 1 << 30
		})
	})
	message, err := room.send("first", Primary, "first input while runtime cannot answer")
	if err != nil {
		t.Fatal(err)
	}
	if got := room.stored().View(Primary); got.Generation != 0 || got.ExecutionID != "" || message.State != MessageAccepted {
		t.Fatalf("with unconfirmed capability: generation %d, execution %s, message %s", got.Generation, got.ExecutionID, message.State)
	}
	rs.fault(func(_ *memoryRepository, f *fakeExecutions) { f.capabilityErrs = 0 })
	room.onRunner(func(r *runner) { r.housekeeping() })
	room.deliveredCount(1)
	got := room.stored().View(Primary)
	process := room.executions.process(got.ExecutionID).record
	if got.Generation != 1 || process.PeerKey == "" || argValue(process.Argv, "--mcp-config") == "" ||
		!strings.Contains(argValue(process.Argv, "--append-system-prompt"), "list_sandboxes") {
		t.Fatalf("next start after repair = generation %d, process %+v", got.Generation, process)
	}
	rs.fault(func(_ *memoryRepository, f *fakeExecutions) {
		if len(f.order) != 1 {
			t.Fatalf("create calls = %v", f.order)
		}
	})
}

func TestMessengerOutgoingDoesNotWidenBeforeProjectionConfirms(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerProject))
	other := rs.open(scopedRoomRequest("other", "99", session.MessengerAll))
	room.start()
	room.assertMessengerList("before")
	rs.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(c Conversation) bool { return c.ID == room.pair.ID && c.Messenger == MessengerOn }
	})
	if _, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("widening = %v", err)
	}
	if list := room.listed("before-confirmation"); list.OK || list.Code != "store_unavailable" {
		t.Fatalf("unconfirmed outgoing list = %+v", list)
	}
	id := room.stored().View(Primary).ExecutionID
	room.executions.sendToSandbox(id, "before-confirmation-send", other.name(), "unconfirmed widening")
	room.eventually("refusal applied in memory", func() bool {
		refused := false
		room.onRunner(func(r *runner) {
			for _, event := range r.unsent {
				if event.Type == EventSandboxMessageRefused && event.Data["code"] == "store_unavailable" {
					refused = len(r.conv.OutsideSends) == 0
				}
			}
		})
		return refused
	})
	rs.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	room.onRunner(func(r *runner) { r.housekeeping() })
	if sent := room.reply(id, "before-confirmation-send"); sent.OK || sent.Code != "store_unavailable" {
		t.Fatalf("a send before confirmation went through: %+v", sent)
	}
	if messages := other.eventsOf(EventSandboxMessage); len(messages) != 0 {
		t.Fatalf("recipient got %+v", messages)
	}
	room.assertMessengerList("after-confirmation", other.name())
	if events := messengerChanges(room); len(events) != 1 || events[0] != session.MessengerAll {
		t.Fatalf("widening published %v", events)
	}
}

func TestOffRoomWaitsForAnUnconfirmedSandboxReadWithoutGainingTools(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("off", "", session.MessengerOff))
	rs.restart(func() {
		rs.sandboxes.mu.Lock()
		defer rs.sandboxes.mu.Unlock()
		rs.sandboxes.getErr = errors.New("sandbox unavailable")
	})
	accepted, err := room.send("first", Primary, "first input before the sandbox read")
	if err != nil || accepted.State != MessageAccepted || room.stored().View(Primary).Generation != 0 {
		t.Fatalf("input during the store outage = %+v, %v", accepted, err)
	}
	if _, err := rs.service.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("snapshot during the store outage = %v", err)
	}
	rs.sandboxes.mu.Lock()
	rs.sandboxes.getErr = nil
	rs.sandboxes.mu.Unlock()
	room.onRunner(func(r *runner) { r.housekeeping() })
	room.deliveredCount(1)
	primary := room.stored().View(Primary)
	process := room.executions.process(primary.ExecutionID).record
	if primary.Generation != 1 || process.PeerKey != "" || argValue(process.Argv, "--mcp-config") != "" {
		t.Fatalf("unconfirmed Off gained tools: generation %d, process %+v", primary.Generation, process)
	}
}

func TestMessengerReadbackWaitsForRecoveryOfAnErasedProjection(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("project", "42", session.MessengerProject))
	rs.service.Close()
	rs.fault(func(m *memoryRepository, _ *fakeExecutions) {
		old := m.pairs[room.pair.ID]
		old.MessengerScope = ""
		m.pairs[room.pair.ID] = old
		m.failLists = 1
	})
	reader := rs.newService()
	t.Cleanup(reader.Close)
	if err := reader.Start(t.Context()); err == nil {
		t.Fatal("the startup inventory should fail once")
	}
	if got, err := reader.Get(t.Context(), "owner", room.pair.ID); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("GET before startup recovery = %+v, %v", got.messengerProjection(), err)
	}
	if err := reader.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := reader.Get(t.Context(), "owner", room.pair.ID); err != nil || got.MessengerScope != "project" {
		t.Fatalf("GET after startup recovery = %+v, %v", got.messengerProjection(), err)
	}
}

func TestMessengerRecoveryDoesNotStartAfterLastInputIsCanceled(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("off", "", session.MessengerOff))
	rs.restart(func() {
		rs.sandboxes.mu.Lock()
		defer rs.sandboxes.mu.Unlock()
		rs.sandboxes.getErr = errors.New("sandbox unavailable")
	})
	accepted, err := room.send("first", Primary, "canceled before capability recovered")
	if err != nil || accepted.State != MessageAccepted {
		t.Fatalf("input during the store outage = %+v, %v", accepted, err)
	}
	if message, err := rs.service.CancelMessage(t.Context(), "owner", room.pair.ID, accepted.ID); err != nil || message.State != MessageCanceled {
		t.Fatalf("cancel = %+v %v", message, err)
	}
	rs.sandboxes.mu.Lock()
	rs.sandboxes.getErr = nil
	rs.sandboxes.mu.Unlock()
	room.onRunner(func(r *runner) { r.housekeeping() })
	if got := room.stored().View(Primary); got.Generation != 0 || got.ExecutionID != "" {
		t.Fatalf("canceled input started a process: %+v", got)
	}
}
