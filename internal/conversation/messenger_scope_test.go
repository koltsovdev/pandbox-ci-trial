package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func scopedRoomRequest(key, repository string, mode session.MessengerMode) CreateRequest {
	request := roomRequest("owner", key, mode == session.MessengerAll)
	request.RepositoryID = repository
	if mode == session.MessengerProject {
		request.MessengerScope = string(mode)
	}
	return request
}

func (h *harness) changeMessenger(wanted, expected session.MessengerMode) (MessengerChangeResult, error) {
	h.t.Helper()
	return h.service.ChangeMessenger(context.Background(), h.pair.OwnerID, h.pair.ID, wanted, expected)
}

func (h *harness) assertMessengerList(requestID string, expected ...string) {
	h.t.Helper()
	slices.Sort(expected)
	if list := h.listed(requestID); !list.OK || !slices.Equal(names(list.Sandboxes), expected) {
		h.t.Fatalf("%s list = %+v, want %v", h.name(), list, expected)
	}
}

func TestProjectMessengerUsesBothSandboxPositions(t *testing.T) {
	rs := newRooms(t)
	project := rs.open(scopedRoomRequest("project", "42", session.MessengerProject))
	same := rs.open(scopedRoomRequest("same", "42", session.MessengerAll))
	other := rs.open(scopedRoomRequest("other", "github:42", session.MessengerAll))
	withoutRepo := rs.room("no-repo", true)
	off := rs.open(scopedRoomRequest("off", "42", session.MessengerOff))
	for _, room := range []*harness{project, same, other, withoutRepo, off} {
		room.start()
	}
	project.assertMessengerList("list", same.name())
	same.assertMessengerList("list", project.name(), other.name(), withoutRepo.name())
	other.assertMessengerList("list", same.name(), withoutRepo.name())
	withoutRepo.assertMessengerList("list", same.name(), other.name())
	if list := off.listed("list"); list.Code != "messenger_unavailable" || list.OK {
		t.Fatalf("off list = %+v", list)
	}
	for _, pair := range [][2]*harness{{project, same}, {same, project}} {
		if sent := pair[0].sendTo("allowed", pair[1].name(), "same repository"); !sent.OK || sent.MessageID == "" {
			t.Fatalf("within the repository: %+v", sent)
		}
		pair[1].deliveredCount(1)
	}
	for _, pair := range [][2]*harness{{project, other}, {other, project}, {project, off}} {
		refused := pair[0].sendTo("denied-"+pair[1].name(), pair[1].name(), "unreachable")
		id := outsideMessageID(pair[0].pair.ID, pair[0].executionOf(Primary), "denied-"+pair[1].name())
		_, err := rs.repo.MessagePayload(context.Background(), pair[1].pair.ID, id, outsidePayloadRef)
		if refused.OK || refused.Code != "unknown_sandbox" || !errors.Is(err, ErrNotFound) {
			t.Fatalf("out of scope: %+v, payload error %v", refused, err)
		}
	}
	// Exclude the caller from List without changing its live projection.
	rs.sandboxes.mu.Lock()
	delete(rs.sandboxes.records, project.pair.SessionID)
	rs.sandboxes.mu.Unlock()
	if list := project.listed("unknown-caller"); list.OK || list.Code != "store_unavailable" {
		t.Fatalf("unknown caller list = %+v", list)
	}
	if sent := project.sendTo("unknown-caller-send", same.name(), "unreachable"); sent.OK || sent.Code != "store_unavailable" {
		t.Fatalf("unknown caller send = %+v", sent)
	}
}

func TestRunningMessengerChangeKeepsExecutionAndCreateIdentity(t *testing.T) {
	rs := newRooms(t)
	request := scopedRoomRequest("switch", "42", session.MessengerAll)
	room := rs.open(request)
	same := rs.open(scopedRoomRequest("same", "42", session.MessengerProject))
	other := rs.open(scopedRoomRequest("other", "99", session.MessengerAll))
	room.start()
	other.start()
	room.eventually("recent configuration", func() bool { return room.stored().ConfigurationRecorded })
	original := room.stored()
	room.assertMessengerList("before", same.name(), other.name())
	other.assertMessengerList("before", room.name())
	changed, err := room.changeMessenger(session.MessengerProject, session.MessengerAll)
	if err != nil || changed != (MessengerChangeResult{Mode: session.MessengerProject, Changed: true}) {
		t.Fatalf("narrowed = %+v, %v", changed, err)
	}
	room.assertMessengerList("after", same.name())
	other.assertMessengerList("after")
	if reply := room.sendTo("send-after", other.name(), "unreachable"); reply.OK || reply.Code != "unknown_sandbox" {
		t.Fatalf("after narrowing: %+v", reply)
	}
	current := room.stored()
	p, q := original.View(Primary), current.View(Primary)
	if p.ExecutionID != q.ExecutionID || p.Generation != q.Generation || p.ConversationID != q.ConversationID ||
		current.Messenger != "" || current.MessengerScope != "project" || current.Configuration.key() != original.Configuration.key() {
		t.Fatalf("projection or immutable create changed unexpectedly: %+v", current)
	}
	if replay, err := rs.service.Create(context.Background(), request); err != nil || replay.ID != original.ID || replay.SessionID != original.SessionID || replay.MessengerScope != "project" {
		t.Fatalf("create replay = %+v, %v", replay, err)
	}
	if changed, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); err != nil || changed != (MessengerChangeResult{Mode: session.MessengerProject}) {
		t.Fatalf("repeat = %+v, %v", changed, err)
	}
	_, err = room.changeMessenger(session.MessengerAll, session.MessengerAll)
	requireMessengerRefusal(t, err, "messenger_stale")
	if changed, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); err != nil || !changed.Changed {
		t.Fatalf("widened = %+v, %v", changed, err)
	}
	room.assertMessengerList("wide", same.name(), other.name())
	other.assertMessengerList("wide", room.name())
	if events := messengerChanges(room); !slices.Equal(events, []session.MessengerMode{session.MessengerProject, session.MessengerAll}) {
		t.Fatalf("change events = %v", events)
	}
	recent := map[string]session.MessengerMode{}
	for _, entry := range room.recent() {
		recent[entry.ConversationID] = session.MessengerPosition(entry.Messenger, entry.MessengerScope)
	}
	if recent[room.pair.ID] != session.MessengerAll || recent[same.pair.ID] != session.MessengerProject {
		t.Fatalf("recent positions = %v", recent)
	}
}

func messengerChanges(h *harness) []session.MessengerMode {
	var modes []session.MessengerMode
	for _, event := range h.eventsOf(EventConversationStatus) {
		if event.Data["reason"] == "messenger_changed" {
			scope, _ := event.Data["messenger_scope"].(string)
			modes = append(modes, session.MessengerPosition(event.Data["messenger"] == MessengerOn, scope))
		}
	}
	return modes
}

func requireMessengerRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *SelectionChangeRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("refusal = %v, want %s", err, code)
	}
}

func TestMessengerChangeRefusesUnsupportedOffMissingRepoAndClosed(t *testing.T) {
	rs := newRooms(t)
	rs.executions.without = map[string]bool{"sandbox-1": true}
	unsupported := rs.open(scopedRoomRequest("unsupported", "42", session.MessengerProject))
	off := rs.open(scopedRoomRequest("off", "42", session.MessengerOff))
	noRepo := rs.room("no-repo", true)
	closed := rs.open(scopedRoomRequest("closed", "42", session.MessengerAll))
	if _, err := rs.service.Stop(context.Background(), "owner", closed.pair.ID); err != nil {
		t.Fatal(err)
	}
	closed.eventually("stopped", func() bool { return closed.stored().Status == StatusStopped })
	for _, tc := range []struct {
		room           *harness
		want, expected session.MessengerMode
		reason         string
	}{
		{unsupported, session.MessengerAll, session.MessengerProject, "messenger_unsupported"},
		{off, session.MessengerProject, session.MessengerAll, "messenger_unavailable"},
		{noRepo, session.MessengerProject, session.MessengerAll, "messenger_repository_required"},
		{closed, session.MessengerProject, session.MessengerAll, "conversation_stopped"},
	} {
		before := tc.room.stored()
		_, err := tc.room.changeMessenger(tc.want, tc.expected)
		requireMessengerRefusal(t, err, tc.reason)
		if after := tc.room.stored(); before.Revision != after.Revision || len(messengerChanges(tc.room)) != 0 {
			t.Fatalf("%s wrote the conversation: %d -> %d", tc.reason, before.Revision, after.Revision)
		}
	}
}

func TestMessengerChangeRecoversBetweenWrites(t *testing.T) {
	for _, from := range []session.MessengerMode{session.MessengerAll, session.MessengerProject} {
		to := session.MessengerProject
		if from == to {
			to = session.MessengerAll
		}
		for _, cut := range []struct {
			name    string
			commit  bool
			restart bool
		}{
			{"sandbox write refused", false, true},
			{"sandbox write stored then Manager restarted", true, true},
			{"sandbox acknowledgement lost then repeated", true, false},
		} {
			t.Run(string(from)+"/"+cut.name, func(t *testing.T) {
				rs := newRooms(t)
				room := rs.open(scopedRoomRequest("switch", "42", from))
				other := rs.open(scopedRoomRequest("other", "99", session.MessengerAll))
				other.start()
				fences := 0
				rs.sandboxes.mu.Lock()
				rs.sandboxes.messengerWrite = func(record session.Record, wanted session.MessengerMode) (bool, error) {
					if record.ID == room.pair.SessionID && record.MessengerMode() == wanted {
						fences++
					}
					if wanted != to || record.MessengerMode() == wanted {
						return true, nil
					}
					return cut.commit, errors.New("sandbox write unconfirmed")
				}
				rs.sandboxes.mu.Unlock()
				if _, err := room.changeMessenger(to, from); !errors.Is(err, ErrUnconfirmed) {
					t.Fatalf("switch at fault = %v", err)
				}
				if room.stored().Messenger == MessengerOn || len(messengerChanges(room)) != 0 {
					t.Fatalf("intermediate state widened or was published: %+v", room.stored())
				}
				other.assertMessengerList("between")
				if cut.restart {
					rs.restart(nil)
				}
				mode := from
				if cut.commit {
					mode = to
				}
				if got := room.get().messengerProjection().mode(); got != mode {
					t.Fatalf("repaired projection = %s, want %s", got, mode)
				}
				if cut.commit {
					result, err := room.changeMessenger(to, from)
					if err != nil || result != (MessengerChangeResult{Mode: to}) || !slices.Equal(messengerChanges(room), []session.MessengerMode{to}) {
						t.Fatalf("repeat = %+v %v, changes %v", result, err, messengerChanges(room))
					}
				} else if len(messengerChanges(room)) != 0 {
					t.Fatalf("aborted change gave an event: %v", messengerChanges(room))
				}
				wantFences := 0
				if cut.restart && (!cut.commit || to == session.MessengerProject) {
					wantFences = 1
				}
				rs.sandboxes.mu.Lock()
				defer rs.sandboxes.mu.Unlock()
				if fences != wantFences {
					t.Fatalf("same-mode fences = %d, want %d", fences, wantFences)
				}
			})
		}
	}
}

func TestProjectMessengerSurvivesOldConversationWriter(t *testing.T) {
	for _, support := range []bool{true, false} {
		name := "runtime supports"
		if !support {
			name = "runtime refuses"
		}
		t.Run(name, func(t *testing.T) {
			rs := newRooms(t)
			room := rs.open(scopedRoomRequest("project", "42", session.MessengerProject))
			room.eventually("recent record", func() bool { return room.stored().ConfigurationRecorded })
			room.start()
			record, err := rs.sandboxes.Get(context.Background(), "owner", room.pair.SessionID)
			if err != nil || record.MessengerMode() != session.MessengerProject {
				t.Fatalf("sandbox = %+v %v", record, err)
			}
			data, _ := bson.Marshal(record)
			var oldSandbox struct {
				Messenger bool `bson:"messenger"`
			}
			if err := bson.Unmarshal(data, &oldSandbox); err != nil || oldSandbox.Messenger {
				t.Fatalf("old sandbox = %+v %v", oldSandbox, err)
			}
			for _, dto := range []any{room.get().Snapshot(), room.recent()[0], room.eventsOf(EventConversationStatus)[0].Data} {
				data, _ := json.Marshal(dto)
				if strings.Contains(string(data), `"messenger":"on"`) || strings.Contains(string(data), `"messenger":true`) || !strings.Contains(string(data), `"messenger_scope":"project"`) {
					t.Fatalf("legacy messenger projection opened: %s", data)
				}
			}
			rs.restart(func() {
				rs.fault(func(m *memoryRepository, f *fakeExecutions) {
					stored := m.pairs[room.pair.ID]
					stored.MessengerScope = "" // a whole-document save by the old release
					m.pairs[room.pair.ID] = stored
					f.capabilityAsks = nil
					if !support {
						f.without = map[string]bool{room.pair.SessionID: true}
					}
				})
			})
			restored := room.get()
			if got := restored.messengerProjection(); got != projectMessenger(session.MessengerProject, support) {
				t.Fatalf("restored = %+v", got)
			}
			rs.fault(func(_ *memoryRepository, f *fakeExecutions) {
				if !slices.Contains(f.capabilityAsks, room.pair.SessionID+" sandbox_messenger_v1") {
					t.Errorf("capability was not checked again: %v", f.capabilityAsks)
				}
			})
		})
	}
}

func TestProjectMessengerKeepsLegacyCreateHashes(t *testing.T) {
	// Captured by building the unmodified 56ea2970.
	for _, tc := range []struct {
		mode             session.MessengerMode
		fingerprint, key string
	}{
		{session.MessengerOff, "f03094e9d73e21347eb5edba07219608094406bdb76b1a8654c24e5b32b984ae", "01e376775bc765b82a8d6af4b95cae1c6d544b67c5f65223d1edcdc8b7140841"},
		{session.MessengerAll, "483d2fb59e070d2e0d5ae7c1078e2b752ce965f2f1d2f87befd3672f21cc9b38", "1bd52cabff9706da69578f0a71aa1656ee739ae7598f964d1c5dec77eb22591e"},
	} {
		r := scopedRoomRequest("key", "42", tc.mode)
		if got := createFingerprint(r); got != tc.fingerprint || r.configuration().key() != tc.key {
			t.Fatalf("%s fingerprint %s, recent key %s", tc.mode, got, r.configuration().key())
		}
	}
	rs := newRooms(t)
	project := scopedRoomRequest("project", "42", session.MessengerProject)
	for _, invalid := range []CreateRequest{
		scopedRoomRequest("missing", " ", session.MessengerProject),
		scopedRoomRequest("not-canonical", "042", session.MessengerProject),
		func() CreateRequest { invalid := project; invalid.Messenger = true; return invalid }(),
		func() CreateRequest { invalid := project; invalid.MessengerScope = "other"; return invalid }(),
	} {
		if _, err := rs.service.Create(context.Background(), invalid); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid create = %v", err)
		}
	}
	if n := rs.sandboxesCreated(); n != 0 {
		t.Fatalf("invalid create had side effects: %d sandboxes", n)
	}
	projectRoom := rs.open(project)
	if _, err := rs.service.Create(context.Background(), scopedRoomRequest("project", "42", session.MessengerAll)); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("same create key changing position = %v", err)
	}
	allRoom := rs.open(scopedRoomRequest("all", "42", session.MessengerAll))
	for _, h := range []*harness{projectRoom, allRoom} {
		h.eventually("recent configuration stored", func() bool { return h.stored().ConfigurationRecorded })
	}
	if rows := projectRoom.recent(); len(rows) != 2 || rows[0].Key == rows[1].Key {
		t.Fatalf("recent configurations = %+v", rows)
	}
}

func TestMessengerSendBoundBeforeNarrowingKeepsItsAdmission(t *testing.T) {
	rs := newRooms(t)
	sender := rs.open(scopedRoomRequest("sender", "42", session.MessengerAll))
	recipient := rs.open(scopedRoomRequest("recipient", "99", session.MessengerAll))
	sender.start()
	execution := sender.executionOf(Primary)
	recipientRunner := recipient.runner()
	entered, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = recipientRunner.call(context.Background(), func() error { close(entered); <-release; return nil })
	}()
	<-entered
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	sender.executions.sendToSandbox(execution, "bound", recipient.name(), "already bound")
	sender.eventually("bound to the recipient", func() bool { return len(sender.stored().OutsideSends) == 1 })
	bound := sender.stored().OutsideSends[0]
	if changed, err := sender.changeMessenger(session.MessengerProject, session.MessengerAll); err != nil || !changed.Changed {
		t.Fatalf("narrowed = %+v, %v", changed, err)
	}
	if received := recipient.eventsOf(EventSandboxMessage); len(received) != 0 {
		t.Fatalf("admitted while recipient runner was held: %+v", received)
	}
	close(release)
	if sent := sender.reply(execution, "bound"); !sent.OK || sent.MessageID != bound.MessageID {
		t.Fatalf("existing binding = %+v", sent)
	}
	recipient.deliveredCount(1)
	if received := recipient.eventsOf(EventSandboxMessage); len(received) != 1 || received[0].Data["message_id"] != bound.MessageID {
		t.Fatalf("earlier binding was not delivered once: %+v", received)
	}
	if sent := sender.sendTo("fresh", recipient.name(), "new request"); sent.OK || sent.Code != "unknown_sandbox" {
		t.Fatalf("new binding after narrowing = %+v", sent)
	}
}

func TestProjectMessengerWideningPreservesToolsAcrossStarts(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("project", "42", session.MessengerProject))
	other := rs.open(scopedRoomRequest("other", "99", session.MessengerAll))
	room.start()
	before := room.stored().View(Primary)
	first := room.executions.process(before.ExecutionID).record
	if first.PeerKey == "" || argValue(first.Argv, "--mcp-config") == "" ||
		!strings.Contains(argValue(first.Argv, "--append-system-prompt"), "list_sandboxes") {
		t.Fatalf("project start did not get the messenger: %+v", first)
	}
	room.assertMessengerList("before")
	if got, err := room.changeMessenger(session.MessengerAll, session.MessengerProject); err != nil || !got.Changed {
		t.Fatalf("widen = %+v, %v", got, err)
	}
	room.assertMessengerList("after", other.name())
	if got := room.stored().View(Primary); got.ExecutionID != before.ExecutionID || got.Generation != before.Generation {
		t.Fatalf("switch changed the process = %+v", got)
	}

	rs.clock.Add(2 * time.Hour)
	room.onRunner(func(r *runner) { r.housekeeping() })
	room.eventually("idle", func() bool { return room.stored().View(Primary).State == AgentIdle })
	if _, err := room.send("wake", Primary, "next turn"); err != nil {
		t.Fatal(err)
	}
	room.deliveredCount(1)
	next := room.executions.process(room.executionOf(Primary)).record
	if next.ID == first.ID || next.PeerKey == "" || argValue(next.Argv, "--mcp-config") == "" {
		t.Fatalf("widened room's next execution = %+v", next)
	}
	room.assertMessengerList("next-generation", other.name())
}

func TestAdoptionTakesProjectMessengerFromSandbox(t *testing.T) {
	h := adoptionHarness(t)
	record := h.sandboxes.existing["sandbox-9"]
	record.RepositoryID, record.MessengerScope = "42", "project"
	h.sandboxes.existing[record.ID] = record
	request := h.adoptRequest("adopt")
	request.MessengerScope = "project"
	if _, err := h.service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("adoption naming the scope = %v", err)
	}
	request.MessengerScope = ""
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	h.waitAgents(AgentIdle, AgentIdle)
	if got := h.stored().messengerProjection(); got != projectMessenger(session.MessengerProject, true) || h.sandboxesCreated() != 0 {
		t.Fatalf("adopted projection = %+v", got)
	}
}

func TestMessengerRecoveryFencesAWriteThatArrivesAfterRepair(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerAll))
	var delayedRevision int64
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(record session.Record, to session.MessengerMode) (bool, error) {
		if to == session.MessengerProject {
			delayedRevision = record.ViewRevision
			return false, errors.New("write still in progress")
		}
		return true, nil
	}
	rs.sandboxes.mu.Unlock()
	if _, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("narrowing = %v", err)
	}
	if got := room.get().Messenger; got != MessengerOn {
		t.Fatalf("narrowing had not applied, want restored All, got %s", got)
	}
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = nil
	rs.sandboxes.mu.Unlock()
	if applied, err := rs.sandboxes.ChangeMessenger(t.Context(), "owner", room.pair.SessionID, session.MessengerAll, session.MessengerProject, delayedRevision); err != nil || applied {
		t.Fatalf("late narrowing after restoring All = %v %v", applied, err)
	}
	if changed, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); err != nil || !changed.Changed {
		t.Fatalf("a fresh narrow = %+v %v", changed, err)
	}
}

func TestInterruptedNarrowingKeepsMessengerOnAnIdlePrimarysNextStart(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerAll))
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(_ session.Record, to session.MessengerMode) (bool, error) {
		return to == session.MessengerAll, nil // a CAS miss while narrowing
	}
	rs.sandboxes.mu.Unlock()
	if _, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("narrowing = %v", err)
	}
	staged := room.stored()
	if staged.messengerProjection() != (messengerProjection{}) {
		t.Fatalf("unconfirmed narrowing projection = %+v", staged.messengerProjection())
	}
	rs.fault(func(_ *memoryRepository, f *fakeExecutions) { f.capabilityErrs = 1 })
	if _, err := room.send("wake", Primary, "next turn"); err != nil {
		t.Fatal(err)
	}
	room.deliveredCount(1)
	if stored := room.stored(); stored.messengerProjection() != (messengerProjection{}) || stored.View(Primary).Generation != 1 {
		t.Fatalf("expected one start before repair: %v, generation %d", stored.messengerProjection(), stored.View(Primary).Generation)
	}
	rs.fault(func(_ *memoryRepository, f *fakeExecutions) {
		if len(f.order) != 1 {
			t.Fatalf("process creates = %v", f.order)
		}
	})
	// Get can now restore All. This must not require another generation
	// to equip it with the tools that the accepted message needs.
	restored := room.get()
	if restored.messengerProjection() != projectMessenger(session.MessengerAll, true) || len(messengerChanges(room)) != 0 {
		t.Fatalf("restored = %+v, changes %v", restored.messengerProjection(), messengerChanges(room))
	}
	process := room.executions.process(restored.View(Primary).ExecutionID).record
	if process.PeerKey == "" || argValue(process.Argv, "--mcp-config") == "" ||
		!strings.Contains(argValue(process.Argv, "--append-system-prompt"), "list_sandboxes") {
		t.Fatalf("start during repair lost the messenger: %+v", process)
	}
}

func TestRunningMessengerToolRepairsInterruptedNarrowing(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("switch", "42", session.MessengerAll))
	other := rs.open(scopedRoomRequest("other", "99", session.MessengerAll))
	room.start()
	rs.sandboxes.mu.Lock()
	rs.sandboxes.messengerWrite = func(_ session.Record, to session.MessengerMode) (bool, error) {
		return to == session.MessengerAll, nil
	}
	rs.sandboxes.mu.Unlock()
	if _, err := room.changeMessenger(session.MessengerProject, session.MessengerAll); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("narrowing = %v", err)
	}
	// No HTTP read between the failed PATCH and the tool request.
	rs.fault(func(_ *memoryRepository, f *fakeExecutions) { f.capabilityErrs = 1 })
	if list := room.listed("store-unavailable"); list.OK || list.Code != "store_unavailable" {
		t.Fatalf("the projection is still unconfirmed: %+v", list)
	}
	room.assertMessengerList("after-store-recovered", other.name())
	if projection := room.stored().messengerProjection(); projection != projectMessenger(session.MessengerAll, true) || len(messengerChanges(room)) != 0 {
		t.Fatalf("tool did not restore the aborted narrowing: %+v, events %v", projection, messengerChanges(room))
	}
}
