package workspace

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/session"
)

type sidebarInventorySource struct {
	Source
	read func(string, []string) (map[string]SessionConversation, error)
}

func TestColdSessionModeFailureRecoversThroughTheActivityTick(t *testing.T) {
	at := time.Now().UTC()
	source := &memorySource{sessions: []session.Record{{
		ID: "pair", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: at,
	}}}
	var reads atomic.Int32
	cfg := DefaultConfig()
	cfg.RefreshEvery = time.Hour
	cfg.ActivityEvery = 10 * time.Millisecond
	manager, err := NewManager(t.Context(), sidebarInventorySource{
		Source: &inventorySource{source: source},
		read: func(string, []string) (map[string]SessionConversation, error) {
			if reads.Add(1) == 1 {
				return nil, context.DeadlineExceeded
			}
			return map[string]SessionConversation{"pair": {Mode: "pair", ActivityAt: at, Integration: chatintegrations.IntegrationTelegram}}, nil
		},
	}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	stream, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for {
		message := nextMessage(t, stream)
		if message.Kind == "session" {
			if data := message.Data.(map[string]any); data["session_mode"] != nil || data["session_integration"] != nil {
				t.Fatalf("first snapshot claims conversation metadata: %v", data)
			}
			break
		}
		if message.Type == "snapshot.end" {
			t.Fatal("first snapshot dropped the session")
		}
	}
	for {
		message := nextMessage(t, stream)
		if message.Type == "resource.upsert" && message.Kind == "session" {
			if data := message.Data.(map[string]any); data["session_mode"] != "pair" || data["session_integration"] != "telegram" {
				t.Fatalf("recovered conversation metadata = %v", data)
			}
			break
		}
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if reads.Load() != 2 || source.loads != 1 {
		t.Fatalf("mode reads = %d, full loads = %d", reads.Load(), source.loads)
	}
}

func (s sidebarInventorySource) SessionConversations(_ context.Context, owner string, ids []string) (map[string]SessionConversation, error) {
	return s.read(owner, ids)
}

func TestInventoryReadsConversationMetadataInOneOwnerBatch(t *testing.T) {
	at := time.Now().UTC()
	source := &memorySource{sessions: []session.Record{
		{ID: "pair", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: at},
		{ID: "standalone", LaunchMode: session.LaunchHeadless, CreationOrigin: session.CreationOriginAPI, Status: session.StateReady, CreatedAt: at.Add(time.Second)},
		{ID: "terminal", Status: session.StateReady, CreatedAt: at.Add(2 * time.Second)},
		{ID: "deleted", LaunchMode: session.LaunchHeadless, Status: session.StateDeleted, CreatedAt: at.Add(3 * time.Second)},
	}}
	calls := 0
	readErr := error(nil)
	manager := &Manager{source: sidebarInventorySource{Source: &inventorySource{source: source}, read: func(owner string, ids []string) (map[string]SessionConversation, error) {
		calls++
		if owner != "owner" || !slices.Equal(ids, []string{"pair", "standalone"}) {
			t.Errorf("unexpected batch %q %v", owner, ids)
		}
		if readErr != nil {
			return nil, readErr
		}
		return map[string]SessionConversation{"pair": {Mode: "pair", ActivityAt: at, Integration: chatintegrations.IntegrationMattermost,
			ServiceControlled: true, AsksQuestions: true, OpenQuestions: []int64{17}}}, nil
	}}}
	assertMetadata := func(snapshot Snapshot, err error) {
		t.Helper()
		if err != nil || len(snapshot.Sessions) != 4 {
			t.Fatalf("inventory = %+v, %v", snapshot.Sessions, err)
		}
		pair, standalone, terminal := snapshot.Sessions[0], snapshot.Sessions[1], snapshot.Sessions[2]
		if pair.SessionMode != "pair" || pair.LastActivityAt == nil || !pair.LastActivityAt.Equal(at) || pair.SessionIntegration != chatintegrations.IntegrationMattermost {
			t.Errorf("pair projection = %+v", pair)
		}
		if !pair.AsksQuestions || !slices.Equal(pair.OpenQuestions, []int64{17}) || standalone.AsksQuestions || standalone.OpenQuestions != nil {
			t.Errorf("questions = %+v, %+v", pair, standalone)
		}
		if !pair.ServiceControlled || !standalone.ServiceControlled || terminal.ServiceControlled {
			t.Errorf("service control = %+v", snapshot.Sessions)
		}
		if standalone.SessionIntegration != chatintegrations.IntegrationAPI || terminal.SessionIntegration != "" {
			t.Errorf("integration without a conversation: standalone = %q, terminal = %q", standalone.SessionIntegration, terminal.SessionIntegration)
		}
		for _, value := range []Session{standalone, terminal} {
			if value.SessionMode != "solo" || value.LastActivityAt != nil {
				t.Errorf("solo without conversation = %+v", value)
			}
		}
	}
	first, err := manager.load(t.Context(), "owner", Snapshot{})
	assertMetadata(first, err)
	readErr = errors.New("read failed")
	assertMetadata(manager.load(t.Context(), "owner", first))
	if calls != 2 {
		t.Fatalf("reads = %d, want 1 each inventory load", calls)
	}
}

func TestHeadlessSandboxIntegrationUsesCreationOriginAcrossLinkChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin session.CreationOrigin
		want   chatintegrations.ConversationIntegration
	}{
		{"web", session.CreationOriginWeb, chatintegrations.IntegrationNone},
		{"historical", "", chatintegrations.IntegrationNone},
		{"api", session.CreationOriginAPI, chatintegrations.IntegrationAPI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := projectSession(session.Record{ID: "sandbox", LaunchMode: session.LaunchHeadless, CreationOrigin: tc.origin})
			applySessionConversation(&value, sessionConversationRead{})
			if value.ServiceControlled != (tc.origin == session.CreationOriginAPI) {
				t.Errorf("service control before the first conversation = %v", value.ServiceControlled)
			}
			for _, step := range []struct {
				name  string
				links chatintegrations.ConversationLinks
				want  chatintegrations.ConversationIntegration
			}{
				{name: "before connect", want: tc.want},
				{name: "connected", links: chatintegrations.ConversationLinks{Telegram: map[string]bool{"conversation": true}}, want: chatintegrations.IntegrationTelegram},
				{name: "after disconnect", want: tc.want},
			} {
				metadata := SessionConversation{Mode: SessionModeSolo, Integration: step.links.Integration("conversation")}
				applySessionConversation(&value, sessionConversationRead{values: map[string]SessionConversation{value.ID: metadata}})
				if value.ServiceControlled {
					t.Errorf("%s: ordinary conversation marked as service controlled", step.name)
				}
				if value.SessionIntegration != step.want {
					t.Errorf("%s: integration = %q, want %q", step.name, value.SessionIntegration, step.want)
				}
			}
		})
	}
}

type changingConversationSource struct {
	Source
	mu      sync.Mutex
	values  map[string]SessionConversation
	batches [][]string
	gate    *readGate
	// ended is the test's end. A held read returns then, so a failed test
	// cannot leave Manager.Close waiting for it.
	ended <-chan struct{}
}

// readGate holds the next metadata reads after they took their values.
type readGate struct{ started, release chan struct{} }

func (s *changingConversationSource) SessionConversations(_ context.Context, _ string, ids []string) (map[string]SessionConversation, error) {
	s.mu.Lock()
	s.batches = append(s.batches, slices.Clone(ids))
	gate := s.gate
	result := make(map[string]SessionConversation, len(ids))
	for _, id := range ids {
		if value, ok := s.values[id]; ok {
			result[id] = value
		}
	}
	s.mu.Unlock()
	if gate != nil {
		select {
		case gate.started <- struct{}{}:
		case <-s.ended:
			return nil, errors.New("test ended")
		}
		select {
		case <-gate.release:
		case <-s.ended:
			return nil, errors.New("test ended")
		}
	}
	return result, nil
}

// hold makes the next reads wait at the returned gate; pass lets later reads
// through again.
func (s *changingConversationSource) hold() readGate {
	s.mu.Lock()
	defer s.mu.Unlock()
	gate := readGate{started: make(chan struct{}), release: make(chan struct{})}
	s.gate = &gate
	return gate
}

func (s *changingConversationSource) pass() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate = nil
}

func (g readGate) waitStarted(t *testing.T, what string) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(4 * time.Second):
		t.Fatalf("%s did not start", what)
	}
}

func (s *changingConversationSource) set(id string, value SessionConversation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[id] = value
}

func subscribeSidebar(t *testing.T, records []session.Record, values map[string]SessionConversation, configure ...func(*Config)) (*Manager, *memorySource, *changingConversationSource, *Subscription) {
	t.Helper()
	source := &memorySource{sessions: records}
	conversations := &changingConversationSource{Source: &inventorySource{source: source}, values: values, ended: t.Context().Done()}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.HeartbeatEvery, cfg.ActivityEvery = time.Hour, time.Hour, time.Hour
	cfg.CoalesceEvery = 5 * time.Millisecond
	for _, change := range configure {
		change(&cfg)
	}
	manager, err := NewManager(t.Context(), conversations, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	stream, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stream.Close)
	for nextMessage(t, stream).Type != "snapshot.end" {
	}
	return manager, source, conversations, stream
}

// tickActivity runs the activity tick's read of the marked sandboxes.
func tickActivity(manager *Manager) {
	marks := manager.activity.take()
	manager.mu.Lock()
	defer manager.mu.Unlock()
	manager.readActivityMarksLocked(marks)
}

func nextSessionUpsert(t *testing.T, stream *Subscription) Message {
	t.Helper()
	for {
		if message := nextMessage(t, stream); message.Type == "resource.upsert" && message.Kind == "session" {
			return message
		}
	}
}

func TestConversationChangeRefreshesOnlyThatSessionSidebarMetadata(t *testing.T) {
	created := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	started := created.Add(time.Hour)
	manager, source, conversations, stream := subscribeSidebar(t, []session.Record{
		{ID: "changed", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
		{ID: "other", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created.Add(time.Second)},
	}, map[string]SessionConversation{
		"changed": {Mode: "solo", ActivityAt: created},
		"other":   {Mode: "pair", ActivityAt: created},
	})

	conversations.set("changed", SessionConversation{Mode: "pair", ActivityAt: started})
	conversations.set("other", SessionConversation{Mode: "solo", ActivityAt: started})
	manager.InvalidateConversations("owner", "changed")

	if message := nextMessage(t, stream); message.Kind != "conversation_list" || message.ID != "changed" {
		t.Fatalf("first delta = %+v, want the conversation list invalidation", message)
	}
	message := nextSessionUpsert(t, stream)
	data := message.Data.(map[string]any)
	if message.ID != "changed" || data["session_mode"] != "pair" || data["last_activity_at"] != started.Format(time.RFC3339) {
		t.Fatalf("session delta = %s %+v", message.ID, data)
	}
	manager.mu.Lock()
	other := manager.owners["owner"].snapshot.Sessions[1]
	manager.mu.Unlock()
	if other.SessionMode != "pair" || !other.LastActivityAt.Equal(created) {
		t.Fatalf("unchanged sandbox was reread: %+v", other)
	}
	source.mu.Lock()
	loads := source.loads
	source.mu.Unlock()
	conversations.mu.Lock()
	defer conversations.mu.Unlock()
	if loads != 1 || len(conversations.batches) != 2 || !slices.Equal(conversations.batches[1], []string{"changed"}) {
		t.Fatalf("full loads = %d, metadata reads = %v", loads, conversations.batches)
	}
}

func TestFullLoadSupersedesAnEarlierScopedSidebarRead(t *testing.T) {
	created := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	manager, _, conversations, stream := subscribeSidebar(t, []session.Record{
		{ID: "changed", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
	}, map[string]SessionConversation{"changed": {Mode: "solo", ActivityAt: created}})

	gate := conversations.hold()
	conversations.set("changed", SessionConversation{Mode: "pair", ActivityAt: created.Add(time.Hour)})
	manager.InvalidateConversations("owner", "changed")
	gate.waitStarted(t, "the scoped sidebar read") // It holds its older answer.
	conversations.pass()
	latest := created.Add(2 * time.Hour)
	conversations.set("changed", SessionConversation{Mode: "solo", ActivityAt: latest})
	manager.mu.Lock()
	manager.startLoadLocked("owner", manager.owners["owner"], triggerPending)
	manager.mu.Unlock()
	message := nextSessionUpsert(t, stream)
	if data := message.Data.(map[string]any); data["session_mode"] != "solo" || data["last_activity_at"] != latest.Format(time.RFC3339) {
		t.Fatalf("full load delta = %+v", data)
	}

	close(gate.release)
	// Nothing else is in flight: the hourly timers cannot start new reads.
	manager.loads.Wait()
	manager.mu.Lock()
	current := manager.owners["owner"].snapshot.Sessions[0]
	manager.mu.Unlock()
	if current.SessionMode != "solo" || !current.LastActivityAt.Equal(latest) {
		t.Fatalf("superseded scoped read published %+v", current)
	}
}

func TestConversationChangeDuringAFullLoadRereadsAfterIt(t *testing.T) {
	created := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	manager, _, conversations, stream := subscribeSidebar(t, []session.Record{
		{ID: "changed", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
	}, map[string]SessionConversation{"changed": {Mode: "solo", ActivityAt: created}})

	older := created.Add(time.Hour)
	conversations.set("changed", SessionConversation{Mode: "pair", ActivityAt: older})
	gate := conversations.hold()
	manager.mu.Lock()
	manager.startLoadLocked("owner", manager.owners["owner"], triggerPending)
	manager.mu.Unlock()
	gate.waitStarted(t, "the full load's metadata read") // It holds metadata read before the change.
	conversations.pass()
	latest := created.Add(2 * time.Hour)
	conversations.set("changed", SessionConversation{Mode: "solo", ActivityAt: latest})
	manager.InvalidateConversations("owner", "changed")
	if message := nextMessage(t, stream); message.Kind != "conversation_list" {
		t.Fatalf("first delta = %+v, want the conversation list invalidation", message)
	}
	close(gate.release)

	for _, want := range []SessionConversation{{Mode: "pair", ActivityAt: older}, {Mode: "solo", ActivityAt: latest}} {
		data := nextSessionUpsert(t, stream).Data.(map[string]any)
		if data["session_mode"] != want.Mode || data["last_activity_at"] != want.ActivityAt.Format(time.RFC3339) {
			t.Fatalf("session delta = %+v, want %+v", data, want)
		}
	}
	conversations.mu.Lock()
	defer conversations.mu.Unlock()
	if last := conversations.batches[len(conversations.batches)-1]; !slices.Equal(last, []string{"changed"}) {
		t.Fatalf("metadata reads = %v, want a final scoped read", conversations.batches)
	}
}

func TestConversationActivityRefreshesTheSidebarWithoutTheConversationList(t *testing.T) {
	created := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	turn := created.Add(time.Hour)
	manager, _, conversations, stream := subscribeSidebar(t, []session.Record{
		{ID: "active", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
	}, map[string]SessionConversation{"active": {Mode: "pair", ActivityAt: created}})

	conversations.set("active", SessionConversation{Mode: "pair", ActivityAt: turn})
	manager.InvalidateConversationActivity("owner", "active")
	tickActivity(manager)
	// The hourly timers send nothing else: the next delta is the session.
	message := nextMessage(t, stream)
	if message.Type != "resource.upsert" || message.Kind != "session" || message.ID != "active" ||
		message.Data.(map[string]any)["last_activity_at"] != turn.Format(time.RFC3339) {
		t.Fatalf("activity delta = %+v, want the session with its new activity", message)
	}
	conversations.mu.Lock()
	defer conversations.mu.Unlock()
	if last := conversations.batches[len(conversations.batches)-1]; !slices.Equal(last, []string{"active"}) {
		t.Fatalf("metadata reads = %v, want a scoped read", conversations.batches)
	}
}

// The batch retry after a failed inventory read must not answer after a
// newer scoped read and undo its delta.
func TestBatchRetryWaitsForARunningScopedRead(t *testing.T) {
	created := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	manager, _, conversations, stream := subscribeSidebar(t, []session.Record{
		{ID: "active", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
	}, map[string]SessionConversation{"active": {Mode: "solo", ActivityAt: created}})

	gate := conversations.hold()
	latest := created.Add(time.Hour)
	conversations.set("active", SessionConversation{Mode: "pair", ActivityAt: latest})
	manager.InvalidateConversationActivity("owner", "active")
	tickActivity(manager)
	gate.waitStarted(t, "the scoped sidebar read")
	conversations.pass()

	manager.mu.Lock()
	owner := manager.owners["owner"]
	owner.sessionModeRetries = 1
	manager.retrySessionModesLocked("owner", owner)
	admitted, retries := owner.sessionModeRead != nil, owner.sessionModeRetries
	manager.mu.Unlock()
	if admitted || retries != 1 {
		t.Fatalf("batch retry admitted = %v with %d retries left, want it to wait for a later tick", admitted, retries)
	}
	close(gate.release)
	if data := nextSessionUpsert(t, stream).Data.(map[string]any); data["session_mode"] != "pair" || data["last_activity_at"] != latest.Format(time.RFC3339) {
		t.Fatalf("scoped delta = %+v", data)
	}
}

func TestScopedReadWaitsForARunningBatchRetry(t *testing.T) {
	created := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	manager, _, conversations, stream := subscribeSidebar(t, []session.Record{
		{ID: "active", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
	}, map[string]SessionConversation{"active": {Mode: "solo", ActivityAt: created}})

	older := created.Add(time.Hour)
	conversations.set("active", SessionConversation{Mode: "pair", ActivityAt: older})
	gate := conversations.hold()
	manager.mu.Lock()
	owner := manager.owners["owner"]
	owner.sessionModeRetries = 1
	manager.retrySessionModesLocked("owner", owner)
	manager.mu.Unlock()
	gate.waitStarted(t, "the batch retry") // It holds the older answer.
	conversations.pass()

	latest := created.Add(2 * time.Hour)
	conversations.set("active", SessionConversation{Mode: "solo", ActivityAt: latest})
	manager.InvalidateConversationActivity("owner", "active")
	tickActivity(manager)
	manager.mu.Lock()
	_, pending := owner.summaryChanges["active"]
	scoped := owner.summaryRead != nil
	manager.mu.Unlock()
	if scoped || !pending {
		t.Fatalf("scoped read started = %v, pending = %v, want it requeued behind the batch", scoped, pending)
	}

	close(gate.release)
	for _, want := range []SessionConversation{{Mode: "pair", ActivityAt: older}, {Mode: "solo", ActivityAt: latest}} {
		data := nextSessionUpsert(t, stream).Data.(map[string]any)
		if data["session_mode"] != want.Mode || data["last_activity_at"] != want.ActivityAt.Format(time.RFC3339) {
			t.Fatalf("session delta = %+v, want %+v", data, want)
		}
	}
}

func TestActivityMarksOfSeveralSandboxesShareOneReadAndOnePublication(t *testing.T) {
	created := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	ids := []string{"alpha", "beta", "gamma"}
	records, values := []session.Record{}, map[string]SessionConversation{}
	for i, id := range ids {
		records = append(records, session.Record{ID: id, LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created.Add(time.Duration(i) * time.Second)})
		values[id] = SessionConversation{Mode: "pair", ActivityAt: created}
	}
	manager, _, conversations, _ := subscribeSidebar(t, records, values)

	turn := created.Add(time.Hour)
	for _, id := range ids {
		conversations.set(id, SessionConversation{Mode: "pair", ActivityAt: turn})
		for range 50 { // a streaming turn marks every stored save
			manager.InvalidateConversationActivity("owner", id)
		}
	}
	conversations.mu.Lock()
	readsBefore := len(conversations.batches)
	conversations.mu.Unlock()
	manager.mu.Lock()
	publicationsBefore := manager.publications
	manager.mu.Unlock()

	tickActivity(manager)
	manager.loads.Wait()

	conversations.mu.Lock()
	reads := conversations.batches[readsBefore:]
	conversations.mu.Unlock()
	manager.mu.Lock()
	publications := manager.publications - publicationsBefore
	sessions := manager.owners["owner"].snapshot.Sessions
	manager.mu.Unlock()
	if len(reads) != 1 || !slices.Equal(reads[0], ids) || publications != 1 {
		t.Fatalf("metadata reads %v and %d publications, want one read of %v and one publication", reads, publications, ids)
	}
	for _, value := range sessions {
		if !value.LastActivityAt.Equal(turn) {
			t.Fatalf("sandbox %s activity = %v, want %v", value.ID, value.LastActivityAt, turn)
		}
	}
}

// Two sandboxes stream for a minute while a third stays idle. Their rows
// move during the turn, the reads stay at one batch per activity tick, and
// the last activity lands after the output stops.
func TestALongStreamingTurnMovesItsRowWithBoundedReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := time.Now().UTC().Truncate(time.Second)
		streaming := []string{"alpha", "beta"}
		manager, _, conversations, _ := subscribeSidebar(t, []session.Record{
			{ID: "alpha", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
			{ID: "beta", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
			{ID: "idle", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
		}, map[string]SessionConversation{
			"alpha": {Mode: "pair", ActivityAt: created},
			"beta":  {Mode: "pair", ActivityAt: created},
			"idle":  {Mode: "pair", ActivityAt: created.Add(time.Second)},
		}, func(cfg *Config) { cfg.ActivityEvery = 5 * time.Second })
		activity := func(id string) time.Time {
			manager.mu.Lock()
			defer manager.mu.Unlock()
			for _, value := range manager.owners["owner"].snapshot.Sessions {
				if value.ID == id && value.LastActivityAt != nil {
					return *value.LastActivityAt
				}
			}
			return time.Time{}
		}
		conversations.mu.Lock()
		readsBefore := len(conversations.batches)
		conversations.mu.Unlock()

		const turn, save = time.Minute, 50 * time.Millisecond
		var last time.Time
		movedDuringTurn := false
		for elapsed := time.Duration(0); elapsed < turn; elapsed += save {
			time.Sleep(save)
			last = time.Now().UTC()
			for _, id := range streaming {
				conversations.set(id, SessionConversation{Mode: "pair", ActivityAt: last})
				manager.InvalidateConversationActivity("owner", id)
			}
			if elapsed == turn/2 {
				synctest.Wait()
				movedDuringTurn = activity("alpha").After(activity("idle"))
			}
		}
		if !movedDuringTurn {
			t.Fatal("the streaming sandbox stayed below the idle one during its turn")
		}
		// Output stops; the next tick reads the final mark.
		time.Sleep(6 * time.Second)
		synctest.Wait()
		for _, id := range streaming {
			if got := activity(id); !got.Equal(last) {
				t.Fatalf("%s activity after the turn = %v, want the final %v", id, got, last)
			}
		}
		conversations.mu.Lock()
		defer conversations.mu.Unlock()
		reads := conversations.batches[readsBefore:]
		// A tick can fall between the two marks. The single-tick test above
		// checks batching when all marks are already pending.
		if limit := int((turn+6*time.Second)/(5*time.Second)) + 1; len(reads) > limit {
			t.Fatalf("%d metadata reads during the turn, want at most %d", len(reads), limit)
		}
		for _, read := range reads {
			if slices.Contains(read, "idle") {
				t.Fatalf("activity tick read the idle sandbox: %v", read)
			}
		}
	})
}

// A mark read by a tick while a batch is in flight waits behind it, and the
// final activity still lands once the batch is done.
func TestAFinalActivityMarkSurvivesABusyBatch(t *testing.T) {
	created := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	manager, _, conversations, stream := subscribeSidebar(t, []session.Record{
		{ID: "active", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: created},
	}, map[string]SessionConversation{"active": {Mode: "pair", ActivityAt: created}})

	gate := conversations.hold()
	older := created.Add(time.Minute)
	conversations.set("active", SessionConversation{Mode: "pair", ActivityAt: older})
	manager.InvalidateConversationActivity("owner", "active")
	tickActivity(manager)
	gate.waitStarted(t, "the activity batch") // It holds the older answer.
	conversations.pass()

	final := created.Add(2 * time.Minute)
	conversations.set("active", SessionConversation{Mode: "pair", ActivityAt: final})
	manager.InvalidateConversationActivity("owner", "active")
	tickActivity(manager)
	close(gate.release)

	for _, want := range []time.Time{older, final} {
		if data := nextSessionUpsert(t, stream).Data.(map[string]any); data["last_activity_at"] != want.Format(time.RFC3339) {
			t.Fatalf("session delta = %+v, want activity %v", data, want)
		}
	}
}

// Once a list signal is sent, a failed summary read must not leave the
// answered card on the sidebar until the next activity or inventory tick.
func TestQuestionSummaryRetriesWithoutAnotherSignal(t *testing.T) {
	for _, mode := range []string{"scoped", "same flush as full load", "superseded by full load", "persistent failure"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testQuestionSummaryRetry(t, mode) })
		})
	}
}

func testQuestionSummaryRetry(t *testing.T, mode string) {
	var reads atomic.Int32
	held, release := make(chan struct{}), make(chan struct{})
	source := &memorySource{sessions: []session.Record{{ID: "room", LaunchMode: session.LaunchHeadless, Status: session.StateReady, CreatedAt: time.Now()}}}
	manager, err := NewManager(t.Context(), sidebarInventorySource{
		Source: &inventorySource{source: source},
		read: func(_ string, _ []string) (map[string]SessionConversation, error) {
			value := SessionConversation{Mode: "solo", AsksQuestions: true}
			n := reads.Add(1)
			switch {
			case n == 1:
				value.OpenQuestions = []int64{17}
			case n == 2 && mode == "superseded by full load":
				close(held)
				select {
				case <-release:
				case <-t.Context().Done():
				}
				value.OpenQuestions = []int64{17}
			case n == 2 || mode == "persistent failure" || n == 3 && mode == "superseded by full load":
				return nil, errors.New("metadata unavailable")
			}
			return map[string]SessionConversation{"room": value}, nil
		},
	}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	stream, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for nextMessage(t, stream).Type != "snapshot.end" {
	}
	if mode == "same flush as full load" {
		manager.Invalidate("owner")
	}
	manager.InvalidateConversations("owner", "room")
	started := time.Now()
	if mode == "superseded by full load" {
		select {
		case <-held:
		case <-time.After(time.Second):
			t.Fatal("scoped read not started")
		}
		manager.Invalidate("owner")
		time.Sleep(450 * time.Millisecond)
		if reads.Load() != 3 {
			t.Fatal("full load did not supersede scoped read")
		}
		close(release)
	}
	time.Sleep(1500*time.Millisecond - time.Since(started))
	synctest.Wait()
	manager.mu.Lock()
	owner := manager.owners["owner"]
	open := owner.snapshot.Sessions[0].OpenQuestions
	manager.mu.Unlock()
	wantReads := int32(3)
	if mode == "superseded by full load" {
		wantReads++
	}
	if reads.Load() != wantReads || (len(open) > 0) != (mode == "persistent failure") {
		t.Fatalf("reads=%d open=%v", reads.Load(), open)
	}
	signals := 0
	for len(stream.queue) > 0 {
		if msg := nextMessage(t, stream); msg.Kind == "conversation_list" {
			signals++
		}
	}
	if signals != 1 {
		t.Fatalf("signals=%d, retry must only refresh the summary", signals)
	}
}
