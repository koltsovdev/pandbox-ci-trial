package conversation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go.mongodb.org/mongo-driver/v2/bson"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
)

// ---- repository ----

type memoryRepository struct {
	mu     sync.Mutex
	pairs  map[string]Conversation
	events map[string][]Event

	// links are the stored subagent links; failLinkInserts fails that many
	// inserts, lostLinkAcks stores that many but reports an error,
	// failLinkLookups fails that many reads; linkLookups counts the reads.
	links                                          map[string]SubagentLink
	failLinkInserts, lostLinkAcks, failLinkLookups int
	linkLookups                                    int
	// floors are the conversations' event floors (the history limit
	// removed their events through them).
	floors map[string]uint64
	// onPayloadRead runs (locked) before a payload read.
	onPayloadRead func(conversationID string)
	// failReplaces fails that many ReplaceConversation calls, like a Mongo timeout.
	failReplaces int
	// lostAcks applies that many ReplaceConversation calls but reports an error, like
	// a write whose acknowledgement was lost.
	lostAcks int
	// failReplace fails (without applying) every ReplaceConversation it matches.
	failReplace func(Conversation) bool
	// failEvent fails (without storing) every InsertConversationEvent it matches;
	// lostEventAcks stores that many events but reports an error.
	failEvent     func(Event) bool
	lostEventAcks int
	// lostInsertAcks stores that many pairs but reports an error; keyLookupErrs
	// answer the next ConversationByIdempotencyKey calls in order (nil: a normal read).
	lostInsertAcks int
	keyLookupErrs  []error
	// failLists fails that many ListOpenConversations calls; failOpenChecks
	// that many OpenConversationOn calls.
	failLists, failOpenChecks int
	// failOpenLookups fails that many OpenConversationIDOn calls.
	failOpenLookups int
	// onKeyMiss runs (unlocked) after a ConversationByIdempotencyKey that
	// found nothing; claimFirst makes InsertConversation check the sandbox
	// claim before the key, as a store may report either duplicate.
	onKeyMiss  func()
	claimFirst bool

	// payloads by conversation/message/ref, outcomes by conversation/message.
	payloads map[string]MessagePayload
	outcomes map[string]Message
	// commands and operationOutcomes are the operation documents (step 3),
	// keyed like the store's; failOperationOutcomes fails that many
	// outcome inserts.
	commands              map[string]OperationCommand
	operationOutcomes     map[string]Operation
	failOperationOutcomes int
	// Simulate a competing insert between a key miss and its reservation.
	beforeOperationInsert func(OperationCommand)
	// failPayloads fails that many payload inserts (nothing stored);
	// lostPayloadAcks stores that many and reports an error. failOutcomes
	// fails that many outcome inserts; failPayloadReads that many reads.
	failPayloads, lostPayloadAcks, failOutcomes, failPayloadReads int
	// recent are the recent configurations by owner and key;
	// failConfigurations fails that many writes (nothing stored),
	// lostConfigurationAcks stores that many and reports an error;
	// configurationWrites counts the writes that reached the store.
	recent                                    map[string]RecentConfiguration
	failConfigurations, lostConfigurationAcks int
	configurationWrites                       int
	// reads are the read places; readWrites counts the writes that reached
	// the store, failReads fails that many of them after they are applied.
	reads                 map[string]uint64
	readWrites, failReads int
}

func newMemoryRepository() *memoryRepository {
	return &memoryRepository{pairs: map[string]Conversation{}, events: map[string][]Event{},
		payloads: map[string]MessagePayload{}, outcomes: map[string]Message{},
		commands: map[string]OperationCommand{}, operationOutcomes: map[string]Operation{}, recent: map[string]RecentConfiguration{}, reads: map[string]uint64{}}
}

// newerSuccess orders recent configurations as the store does: by
// SucceededAt, then ConversationID.
func newerSuccess(e, than RecentConfiguration) bool {
	if !e.SucceededAt.Equal(than.SucceededAt) {
		return e.SucceededAt.After(than.SucceededAt)
	}
	return e.ConversationID > than.ConversationID
}

func (m *memoryRepository) RecordConfiguration(_ context.Context, e RecentConfiguration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failConfigurations > 0 {
		m.failConfigurations--
		return errors.New("recent configuration write failed")
	}
	m.configurationWrites++
	id := e.OwnerID + "/" + e.Key
	if stored, exists := m.recent[id]; !exists || newerSuccess(e, stored) {
		e.Configuration = *e.Configuration.clone()
		m.recent[id] = e
	}
	if m.lostConfigurationAcks > 0 {
		m.lostConfigurationAcks--
		return errors.New("recent configuration write acknowledgement lost")
	}
	return nil
}

func (m *memoryRepository) RecentConfigurations(_ context.Context, owner string, limit int) ([]RecentConfiguration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var entries []RecentConfiguration
	for _, e := range m.recent {
		if e.OwnerID == owner {
			e.Configuration = *e.Configuration.clone()
			entries = append(entries, e)
		}
	}
	slices.SortFunc(entries, func(a, b RecentConfiguration) int {
		if newerSuccess(a, b) {
			return -1
		}
		return 1
	})
	return entries[:min(limit, len(entries))], nil
}

func payloadKey(conversationID, messageID, ref string) string {
	return conversationID + "/" + messageID + "/" + ref
}

func (m *memoryRepository) InsertMessagePayload(_ context.Context, p MessagePayload) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPayloads > 0 {
		m.failPayloads--
		return false, errors.New("payload insert failed")
	}
	key := payloadKey(p.ConversationID, p.MessageID, p.Ref)
	if _, exists := m.payloads[key]; exists {
		return false, nil
	}
	if p.IdempotencyKey != "" && m.keyTakenLocked(p.ConversationID, p.IdempotencyKey) {
		return false, nil
	}
	m.payloads[key] = storedPayload(p)
	if m.lostPayloadAcks > 0 {
		m.lostPayloadAcks--
		return false, errors.New("payload insert acknowledgement lost")
	}
	return true, nil
}

func (m *memoryRepository) MessagePayload(_ context.Context, conversationID, messageID, ref string) (MessagePayload, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onPayloadRead != nil {
		m.onPayloadRead(conversationID)
	}
	if m.failPayloadReads > 0 {
		m.failPayloadReads--
		return MessagePayload{}, errors.New("payload read failed")
	}
	p, ok := m.payloads[payloadKey(conversationID, messageID, ref)]
	if !ok {
		return MessagePayload{}, ErrNotFound
	}
	return storedPayload(p), nil
}

// keyTakenLocked: one key space for messages and operations, like the
// store's unique (conversation_id, idempotency_key) index.
func (m *memoryRepository) keyTakenLocked(conversationID, key string) bool {
	_, err := m.commandByKeyLocked(conversationID, key)
	return err == nil
}

func (m *memoryRepository) commandByKeyLocked(conversationID, key string) (Command, error) {
	for _, p := range m.payloads {
		if p.ConversationID == conversationID && p.IdempotencyKey == key {
			payload := storedPayload(p)
			return Command{Payload: &payload}, nil
		}
	}
	for _, c := range m.commands {
		if c.ConversationID == conversationID && c.IdempotencyKey == key {
			command := c
			return Command{Operation: &command}, nil
		}
	}
	return Command{}, ErrNotFound
}

func (m *memoryRepository) CommandByKey(_ context.Context, conversationID, key string) (Command, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.commandByKeyLocked(conversationID, key)
}

func (m *memoryRepository) InsertOperationCommand(_ context.Context, c OperationCommand) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if hook := m.beforeOperationInsert; hook != nil {
		m.beforeOperationInsert = nil
		hook(c)
	}
	id := c.ConversationID + "/op/" + c.OperationID
	if _, exists := m.commands[id]; exists || m.keyTakenLocked(c.ConversationID, c.IdempotencyKey) {
		return false, nil
	}
	m.commands[id] = c
	return true, nil
}

func (m *memoryRepository) InsertOperationOutcome(_ context.Context, o Operation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failOperationOutcomes > 0 {
		m.failOperationOutcomes--
		return errors.New("operation outcome insert failed")
	}
	id := o.ConversationID + "/op/" + o.ID
	o = cloneOperations([]Operation{o})[0]
	if stored, exists := m.operationOutcomes[id]; exists {
		if !SameOperationOutcome(stored, o) {
			return ErrConflict
		}
		return nil
	}
	m.operationOutcomes[id] = o
	return nil
}

func (m *memoryRepository) OperationOutcome(_ context.Context, conversationID, operationID string) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.operationOutcomes[conversationID+"/op/"+operationID]
	if !ok {
		return Operation{}, ErrNotFound
	}
	return cloneOperations([]Operation{o})[0], nil
}

func (m *memoryRepository) InsertMessageOutcome(_ context.Context, message Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failOutcomes > 0 {
		m.failOutcomes--
		return errors.New("outcome insert failed")
	}
	key := message.ConversationID + "/" + message.ID
	message = cloneMessages([]Message{message})[0]
	message.Text, message.Attachments = "", nil
	if stored, exists := m.outcomes[key]; exists {
		if !SameOutcome(stored, message) {
			return ErrConflict
		}
		return nil
	}
	m.outcomes[key] = message
	return nil
}

func (m *memoryRepository) MessageOutcome(_ context.Context, conversationID, messageID string) (Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	message, ok := m.outcomes[conversationID+"/"+messageID]
	if !ok {
		return Message{}, ErrNotFound
	}
	return cloneMessages([]Message{message})[0], nil
}

func (m *memoryRepository) InsertConversation(_ context.Context, p Conversation) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	claimed := func() bool {
		// Like Mongo's unique open_session: one open conversation per sandbox.
		for _, existing := range m.pairs {
			if p.OpenSession != "" && existing.OpenSession == p.OpenSession ||
				p.LaunchSession != "" && existing.LaunchSession == p.LaunchSession {
				return true
			}
		}
		return false
	}
	if m.claimFirst && claimed() {
		return false, ErrSandboxBusy
	}
	for _, existing := range m.pairs {
		if existing.OwnerID == p.OwnerID && existing.IdempotencyKey == p.IdempotencyKey {
			return false, nil
		}
	}
	if claimed() {
		return false, ErrSandboxBusy
	}
	m.pairs[p.ID] = persisted(p)
	if m.lostInsertAcks > 0 {
		m.lostInsertAcks--
		return false, errors.New("acknowledgement lost")
	}
	return true, nil
}

func (m *memoryRepository) OpenConversationIDOn(_ context.Context, ownerID, sessionID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failOpenLookups > 0 {
		m.failOpenLookups--
		return "", errors.New("read timeout")
	}
	ids := []string{}
	for _, p := range m.pairs {
		if p.OwnerID == ownerID && p.SessionID == sessionID && !p.Status.Terminal() {
			ids = append(ids, p.ID)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return "", nil
	}
	return ids[0], nil
}

func (m *memoryRepository) OpenConversationOn(_ context.Context, sessionID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failOpenChecks > 0 {
		m.failOpenChecks--
		return false, errors.New("read timeout")
	}
	for _, p := range m.pairs {
		if p.SessionID == sessionID && !p.Status.Terminal() {
			return true, nil
		}
	}
	return false, nil
}

func (m *memoryRepository) ConversationByID(_ context.Context, id string) (Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pairs[id]
	if !ok {
		return Conversation{}, ErrNotFound
	}
	return clonePair(p), nil
}

func (m *memoryRepository) ChatFileDeliveryOpen(_ context.Context, ownerID, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pairs[id]
	return ok && p.OwnerID == ownerID && !p.Status.Terminal() && p.StopStatus == "", nil
}

func (m *memoryRepository) ConversationByIdempotencyKey(ctx context.Context, owner, key string) (Conversation, error) {
	p, err := m.conversationByKey(owner, key)
	m.mu.Lock()
	miss := m.onKeyMiss
	m.mu.Unlock()
	if errors.Is(err, ErrNotFound) && miss != nil {
		miss()
	}
	return p, err
}

func (m *memoryRepository) conversationByKey(owner, key string) (Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.keyLookupErrs) > 0 {
		err := m.keyLookupErrs[0]
		m.keyLookupErrs = m.keyLookupErrs[1:]
		if err != nil {
			return Conversation{}, err
		}
	}
	for _, p := range m.pairs {
		if p.OwnerID == owner && p.IdempotencyKey == key {
			return clonePair(p), nil
		}
	}
	return Conversation{}, ErrNotFound
}

func (m *memoryRepository) ReplaceConversation(_ context.Context, p Conversation) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failReplaces > 0 {
		m.failReplaces--
		return false, errors.New("write timeout")
	}
	if m.failReplace != nil && m.failReplace(p) {
		return false, errors.New("write timeout")
	}
	// Like Mongo: a document holds at most 16 MiB.
	if raw, err := bson.Marshal(p); err != nil || len(raw) > 16<<20 {
		return false, fmt.Errorf("document too large: %d bytes", len(raw))
	}
	if current, ok := m.pairs[p.ID]; !ok || current.Revision != p.Revision-1 {
		return false, nil
	}
	m.pairs[p.ID] = persisted(p)
	if m.lostAcks > 0 {
		m.lostAcks--
		return false, errors.New("acknowledgement lost")
	}
	return true, nil
}

func (m *memoryRepository) ListOpenConversations(context.Context) ([]Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failLists > 0 {
		m.failLists--
		return nil, errors.New("server selection timeout")
	}
	var result []Conversation
	for _, p := range m.pairs {
		if !p.Settled() {
			result = append(result, clonePair(p))
		}
	}
	return result, nil
}

func (m *memoryRepository) ConversationEventsEnd(_ context.Context, id string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	end := m.floors[id]
	for _, e := range m.events[id] {
		end = max(end, e.Seq)
	}
	return end, nil
}

// removeMessagesLocked removes a settled conversation's message set as the
// history limit does: the mark (with a revision), then the documents.
func (m *memoryRepository) removeMessagesLocked(id string) {
	p := m.pairs[id]
	now := time.Now()
	p.MessagesRemovedAt, p.Revision = &now, p.Revision+1
	m.pairs[id] = p
	for key, payload := range m.payloads {
		if payload.ConversationID == id {
			delete(m.payloads, key)
		}
	}
	for key, outcome := range m.outcomes {
		if outcome.ConversationID == id {
			delete(m.outcomes, key)
		}
	}
	for key, command := range m.commands {
		if command.ConversationID == id {
			delete(m.commands, key)
		}
	}
	for key, outcome := range m.operationOutcomes {
		if outcome.ConversationID == id {
			delete(m.operationOutcomes, key)
		}
	}
}

// evict removes a conversation's events through seq, as the history limit
// does: the floor first.
func (m *memoryRepository) evict(id string, through uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.floors == nil {
		m.floors = map[string]uint64{}
	}
	m.floors[id] = max(m.floors[id], through)
	m.events[id] = slices.DeleteFunc(m.events[id], func(e Event) bool { return e.Seq <= through })
}

func (m *memoryRepository) InsertConversationEvent(_ context.Context, e Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failEvent != nil && m.failEvent(e) {
		return errors.New("insert timeout")
	}
	if e.Seq <= m.floors[e.ConversationID] {
		return ErrEventEvicted
	}
	for _, existing := range m.events[e.ConversationID] {
		if existing.Seq == e.Seq {
			return errors.New("duplicate event sequence")
		}
	}
	m.events[e.ConversationID] = append(m.events[e.ConversationID], e)
	if m.lostEventAcks > 0 {
		m.lostEventAcks--
		return errors.New("acknowledgement lost")
	}
	return nil
}

func (m *memoryRepository) ConversationEventsAfter(_ context.Context, id string, after uint64, limit int) ([]Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Event
	after = max(after, m.floors[id])
	for _, e := range m.events[id] {
		if e.Seq > after && len(result) < limit {
			result = append(result, e)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Seq < result[j].Seq })
	return result, nil
}

func (m *memoryRepository) InsertSubagentLink(_ context.Context, link SubagentLink) (SubagentLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failLinkInserts > 0 {
		m.failLinkInserts--
		return SubagentLink{}, errors.New("link insert failed")
	}
	if m.links == nil {
		m.links = map[string]SubagentLink{}
	}
	stored, ok := m.links[link.ID]
	if !ok {
		m.links[link.ID], stored = link, link
	}
	if m.lostLinkAcks > 0 {
		m.lostLinkAcks--
		return SubagentLink{}, errors.New("acknowledgement lost")
	}
	return stored, nil
}

func (m *memoryRepository) SubagentLinkByID(_ context.Context, id string) (SubagentLink, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.linkLookups++
	if m.failLinkLookups > 0 {
		m.failLinkLookups--
		return SubagentLink{}, false, errors.New("link lookup failed")
	}
	link, ok := m.links[id]
	return link, ok, nil
}

// clonePair deep-copies every field, like the Mongo store (which also keeps
// the json:"-" fields).
func clonePair(p Conversation) Conversation { return p.Clone() }

// persisted is what a store keeps: no field that is never stored (bson "-").
func persisted(p Conversation) Conversation {
	p = p.Clone()
	p.Unpublished = 0
	for index := range p.Participants {
		p.Participants[index].Stream, p.Participants[index].Observation = nil, nil
	}
	for index := range p.Finished {
		p.Finished[index].Text, p.Finished[index].Attachments = "", nil
	}
	return p
}

// storedPayload is a deep copy of a payload: what a store keeps, sharing
// no bytes with the caller.
func storedPayload(p MessagePayload) MessagePayload {
	p.Files = slices.Clone(p.Files)
	return p
}

// ---- sandboxes ----

type fakeSandboxes struct {
	mu      sync.Mutex
	ready   bool
	created []session.CreateRequest
	// status, when set, is the sandbox's status once ready.
	status session.State
	// existing are sandboxes that exist before any create (adoption), by
	// ID; getErr fails every Get like an unreadable store.
	existing       map[string]session.Record
	getErr         error
	messengerWrite func(session.Record, session.MessengerMode) (commit bool, err error)
	// gets counts the reads.
	gets int
	// distinct gives every created sandbox its own ID (sandbox-N), so
	// several conversations can be open at once.
	distinct bool
	// tools are the ready sandbox's tools (their CLI versions).
	tools []session.Tool
	// recovery is the sandbox's automatic recovery, when one runs or stopped.
	recovery *session.RecoveryLifecycle
	// records are what a create stored of each sandbox by ID: its owner,
	// its one-word name (fakeSandboxNames in order), its repository and its messenger option. listErr fails every
	// List.
	records           map[string]session.Record
	listErr           error
	readWorkspaceFile func(string, string, string, int64) ([]byte, error)
}

// fakeSandboxNames are the names created sandboxes get, in order.
var fakeSandboxNames = []string{
	"io", "europa", "ganymede", "callisto", "amalthea", "thebe", "adrastea", "metis",
	"himalia", "elara", "lysithea", "leda", "ananke", "carme", "pasiphae", "sinope",
}

func (f *fakeSandboxes) ReadWorkspaceFile(_ context.Context, _ string, sessionID, incarnation, path string, limit int64) ([]byte, error) {
	if f.readWorkspaceFile == nil {
		return nil, session.ErrWorkspaceFileUnavailable
	}
	return f.readWorkspaceFile(sessionID, incarnation, path, limit)
}

func (f *fakeSandboxes) Create(_ context.Context, request session.CreateRequest) (session.Record, error) {
	if err := session.ValidateCreate(request); err != nil {
		return session.Record{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, request)
	id := "sandbox-1"
	if f.distinct {
		id = fmt.Sprintf("sandbox-%d", len(f.created))
	}
	if f.records == nil {
		f.records = map[string]session.Record{}
	}
	if _, stored := f.records[id]; !stored {
		slot := len(f.records)
		f.records[id] = session.Record{ID: id, OwnerID: request.OwnerID, RepositoryID: request.RepositoryID, Messenger: request.Messenger,
			MessengerScope: request.MessengerScope,
			LaunchMode:     request.LaunchMode, Capabilities: slices.Clone(request.Capabilities),
			DisplayIdentity: &session.DisplayIdentity{Name: fakeSandboxNames[slot]}, NamespaceSlot: &slot}
	}
	return session.Record{ID: id, OwnerID: request.OwnerID, Status: session.StateProvisioning}, nil
}

// List returns the owner's sandboxes, each as Get returns it.
func (f *fakeSandboxes) List(ctx context.Context, owner string) ([]session.Record, error) {
	f.mu.Lock()
	ids, err := slices.Sorted(maps.Keys(f.records)), f.listErr
	for id := range f.existing {
		if _, created := f.records[id]; !created {
			ids = append(ids, id)
		}
	}
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var records []session.Record
	for _, id := range ids {
		if record, err := f.Get(ctx, owner, id); err == nil {
			records = append(records, record)
		}
	}
	return records, nil
}

// identified adds what the create stored of a sandbox to its record.
func (f *fakeSandboxes) identified(record session.Record) session.Record {
	if stored, ok := f.records[record.ID]; ok {
		record.OwnerID, record.RepositoryID, record.Messenger = stored.OwnerID, stored.RepositoryID, stored.Messenger
		record.MessengerScope, record.ViewRevision = stored.MessengerScope, stored.ViewRevision
		record.LaunchMode, record.Capabilities = stored.LaunchMode, slices.Clone(stored.Capabilities)
		record.DisplayIdentity, record.NamespaceSlot = stored.DisplayIdentity, stored.NamespaceSlot
	}
	return record
}

func (f *fakeSandboxes) ChangeMessenger(_ context.Context, owner, id string, from, to session.MessengerMode, revision int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	records := f.records
	if _, exists := f.existing[id]; exists {
		records = f.existing
	}
	record, ok := records[id]
	if !ok || record.OwnerID != owner || record.MessengerMode() != from || record.ViewRevision != revision {
		return false, nil
	}
	commit, err := true, error(nil)
	if f.messengerWrite != nil {
		commit, err = f.messengerWrite(record, to)
	}
	if commit {
		record.Messenger, record.MessengerScope = to == session.MessengerAll, ""
		record.ViewRevision++
		if to == session.MessengerProject {
			record.MessengerScope = string(to)
		}
		records[id] = record
	}
	return commit, err
}

func (f *fakeSandboxes) Get(_ context.Context, owner, id string) (session.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if f.getErr != nil {
		return session.Record{}, f.getErr
	}
	if record, ok := f.existing[id]; ok {
		if record.OwnerID != owner {
			return session.Record{}, session.ErrNotFound
		}
		return record, nil
	} else if f.existing != nil && id != "sandbox-1" {
		return session.Record{}, session.ErrNotFound // neither existing nor created
	}
	if stored, ok := f.records[id]; ok && stored.OwnerID != owner {
		return session.Record{}, session.ErrNotFound
	}
	if !f.ready {
		return f.identified(session.Record{ID: id, OwnerID: owner, Status: session.StateProvisioning}), nil
	}
	status := session.StateReady
	if f.status != "" {
		status = f.status
	}
	record := session.Record{ID: id, OwnerID: owner, Status: status, RuntimeReachable: true, Tools: slices.Clone(f.tools)}
	if f.recovery != nil {
		value := *f.recovery
		record.Status, record.RuntimeReachable, record.Lifecycle.Recovery = session.StateFailed, false, &value
	}
	return f.identified(record), nil
}

// ---- executions: scripted live processes ----

type fakeProcess struct {
	// repeated: the process repeated its thread's stored usage (codexUsage);
	// thread is the Codex thread it opened (thread-1 until one is).
	repeated bool
	thread   string
	record   execution.Record
	events   []execution.Event
	ended    bool
	exit     int
	inputs   [][]byte
	replies  []execution.PeerDecision
	// replied are the request IDs of replies, in the same order.
	replied []string
	turn    string // Codex running turn
	turns   int
	hold    bool // keep turns running until released (Claude: no result row)
	// claudeOpen is the message of a held Claude turn, claudeEnd the result
	// row that ends it.
	claudeOpen string
	claudeEnd  string
	// claudeOwn: a held turn the CLI started on its own (ownClaudeTurn);
	// claudeScope: the messages an interrupt may name to stop the turn
	// that runs (the latest turn a message opened, kept by the turns of
	// its own that follow); claudeQueue, with queueInput: messages written
	// while a turn was held, run in order once it ends, like the CLI's
	// queue.
	claudeOwn   bool
	claudeScope []string
	queueInput  bool
	claudeQueue [][]byte
	// interruptRest is the second half of a split interrupt (its answer or
	// its turn's end), pushed by flushInterrupt.
	interruptRest string
	// seq is the last journal sequence; gaps are frames that report
	// sequences the journal no longer holds, keyed by the event index they
	// precede.
	seq  uint64
	gaps map[int]execution.StreamGap
	// inputSeq, inputData and inputResult: the highest input sequence the
	// runtime resolved for this process, as the runtime agent keeps it.
	inputSeq    int64
	inputData   string
	inputResult string
}

type fakeExecutions struct {
	mu sync.Mutex
	// without names the sandboxes whose runtime lacks every optional
	// capability; capabilityErrs fails that many RuntimeHas calls;
	// capabilityAsks lists the calls ("sandbox capability").
	without        map[string]bool
	capabilityErrs int
	capabilityAsks []string
	// changed is closed and replaced on every change; a channel (not a
	// sync.Cond) keeps waiting streams durably blocked inside synctest.
	changed     chan struct{}
	processes   map[string]*fakeProcess
	order       []string
	cancels     []string
	createCalls int
	// cancelReasons are the causes of every Cancel call, accepted or not.
	cancelReasons []execution.CancelReason
	// failCancels refuses that many Cancel calls before admission: the
	// process keeps running, like a failed lookup or cancellation CAS.
	failCancels int
	// lostCreateAcks accepts that many new executions and then reports an
	// error, like a lost acknowledgement of the execution insert.
	lostCreateAcks int
	// createEnded makes a new execution end before Create answers: Create
	// returns its terminal record.
	createEnded bool
	// runtimeFull makes the runtime reject every new execution before
	// acceptance with this code (capacity_exhausted, ...): stored failed,
	// start_rejected, like execution.Service does.
	runtimeFull string
	// dispatchLost stores every new execution as dispatching, its start not
	// confirmed (a lost dispatch answer): admit or rejectDispatch decides.
	dispatchLost bool
	// keyConflicts makes Create refuse a stored key like a changed request
	// (ErrInvalidInput, as execution.Service does); createRefusal refuses
	// every Create before anything is stored.
	keyConflicts  bool
	createRefusal error
	// onRefusal runs (locked) when Create answers createRefusal; keyLookups
	// counts LookupByIdempotencyKey calls.
	onRefusal  func()
	keyLookups int
	// lookupFails fails that many Lookup calls like an unreadable store.
	lookupFails int
	// others are executions of the sandbox V1 did not start (List and Get
	// show them); refreshed is what Get reads for one of them from its
	// runtime, failGets the IDs whose Get fails. list, when set, answers
	// List instead.
	others    map[string]execution.Record
	refreshed map[string]execution.Record
	failGets  map[string]bool
	list      func(cursor string) (execution.Page, error)
	lists     int
	// fatalStreams fails that many Stream calls with a non-retryable error,
	// like a journal V1 cannot follow.
	fatalStreams int
	// slowCancels accepts a cancellation without ending the process: it
	// ends later, by end(), like a real process that takes time to exit.
	slowCancels bool
	// onCreate and onCancel run (unlocked) after every accepted Create and
	// CancelFor, with the execution ID.
	onCreate, onCancel func(id string)
	// retainResources makes a process that ends leave resources running
	// (resource_state retained) until released; holdResources keeps them
	// running across ReleaseResources too. releases are the IDs released.
	retainResources, holdResources bool
	releases                       []string
	// inputCalls counts every Input call per execution, refused ones too.
	inputCalls map[string]int
	// streamCalls counts every Stream call per execution; streamAfter is
	// the cursor each call asked to read after.
	streamCalls map[string]int
	streamAfter map[string][]uint64
	// blockCreate, when set, holds every Create until closed or until its
	// context ends (then nothing is created): a Manager that dies in launch.
	blockCreate chan struct{}
	// failInputs refuses that many stdin writes before they are sent;
	// closedInputs refuses every write to these executions as closed.
	failInputs   int
	closedInputs map[string]bool
	// plainRuntime has no sequenced input (an older runtime agent);
	// forgetSequences lost them (its runtime restarted); ambiguousClose
	// answers a plain write to a closed input like that agent: closed,
	// without saying whether the write began.
	plainRuntime    bool
	forgetSequences bool
	ambiguousClose  map[string]bool
	// ambiguousOnce: every sequenced write to these executions gets no
	// usable answer (the runtime may have written it; here it did not).
	ambiguousOnce map[string]bool
	// holdInputs holds every sequenced write until it is closed; a Manager
	// that dies meanwhile (its context ends) never writes. heldInputs
	// counts the writes it held.
	holdInputs   chan struct{}
	holdNewTurns bool
	heldInputs   int
	// sequences are the input sequences of every InputOnce call per
	// execution, in order.
	sequences map[string][]int64
	// lostInputAcks writes that many inputs to stdin, unread by the provider,
	// and then reports a lost runtime reply.
	lostInputAcks int
	// Interrupts (Codex turn/interrupt, Claude interrupt control requests):
	// interrupts records their targets; interruptEndFirst pushes the turn's
	// end before the answer, interruptSplit holds the second of the two
	// (flushInterrupt), interruptMalformed answers what V1 cannot read.
	interrupts         []string
	refuseWrite        func(data []byte) bool // the runtime writes none of a matching input
	ambiguousWrite     func(data []byte) bool // a matching input's outcome is not known (it was written)
	interruptEndFirst  bool
	interruptSplit     bool
	interruptMalformed bool
	// interruptUnselected: a Claude CLI that does not read the interrupt's
	// selector: it stops whatever turn runs and its answer names no turn.
	interruptUnselected bool
	// interruptError: a Claude CLI that answers the interrupt with an
	// error and stops nothing.
	interruptError bool
	// failInitialize makes a Codex app-server refuse initialize; silent
	// methods get no answer at all.
	failInitialize bool
	silent         map[string]bool
	// resumeTurns is the size of the history a thread/resume answer carries
	// unless the request excludes the turns, as Codex does; such an answer
	// is printed in chunks, as the runtime reads a long line.
	resumeTurns int
	// refuse answers every request of a method with this JSON-RPC error.
	refuse map[string]map[string]any
	// terminals is what thread/backgroundTerminals/list answers per
	// execution (an empty list when unset).
	terminals map[string]any
	now       func() time.Time
	// claudeSessions are session IDs that received input, as the real CLI
	// only creates a conversation then.
	claudeSessions map[string]bool
	// incarnation is the runtime the stream reports on attach; dropStreams
	// fails that many Stream calls with a transient error; breaks counts
	// reconnects, and a stream begun before one ends with that error.
	incarnation string
	dropStreams int
	breaks      uint64
	// holdCaughtUp, when set, delays every caught_up frame until closed: a
	// backlog that takes long to read. detach, when set, keeps every new
	// Stream call from reading anything until closed: V1 is cut off from
	// the runtime while the process goes on.
	holdCaughtUp chan struct{}
	detach       chan struct{}
	// backlogUntil, when set, keeps a stream reading what is appended as
	// its backlog, with no caught_up frame, until closed: output written
	// before or after the stream attached comes before its catch-up alike.
	backlogUntil chan struct{}
	// reported is what the provider says a process runs with: the fields of
	// the Codex thread answer (model, reasoningEffort, serviceTier; nil is a
	// JSON null) and the Claude init model.
	reported map[string]any
	// codexUsage makes the app-server report usage as the probe recorded it
	// (token_usage_per_response): thread/started for a new thread, one
	// tokenUsage update per response with the thread's running sum, and
	// after a resume the stored sum repeated once under an earlier turn.
	// Where the repeat comes is a race in codex 0.166 and 0.167 alike (probe
	// token_usage_per_response): right after the thread/resume answer
	// (usageRepeat ""), or after the next turn/start request, before its
	// answer and turn/started ("turn_start"). "late" puts it after
	// turn/started (never observed) and "none" leaves it out (a thread
	// without a stored sum).
	// threadResponses counts each thread's responses; responseUsage is one
	// response's usage (input, cached, output, reasoning).
	codexUsage  bool
	usageRepeat string
	// threadStartedLost: thread/started is lost in a journal gap.
	threadStartedLost bool
	threadResponses   map[string]int64
	threadLastTurn    map[string]string
	responseUsage     [4]int64
	// startedAt is the StartedAt of every execution created.
	startedAt *time.Time
}

// codexUsageLine is a tokenUsage update of thread naming turn: its running
// sum after responses responses (last is the latest response's).
func (f *fakeExecutions) codexUsageLine(thread, turn string, responses int64) string {
	u := f.responseUsage
	total := map[string]any{"totalTokens": responses * (u[0] + u[2]), "inputTokens": responses * u[0], "cachedInputTokens": responses * u[1],
		"cacheWriteInputTokens": 0, "outputTokens": responses * u[2], "reasoningOutputTokens": responses * u[3]}
	last := map[string]any{"totalTokens": u[0] + u[2], "inputTokens": u[0], "cachedInputTokens": u[1], "cacheWriteInputTokens": 0, "outputTokens": u[2], "reasoningOutputTokens": u[3]}
	encoded, _ := json.Marshal(map[string]any{"method": "thread/tokenUsage/updated", "params": map[string]any{"threadId": thread, "turnId": turn,
		"tokenUsage": map[string]any{"total": total, "last": last, "modelContextWindow": 258400}}})
	return string(encoded) + "\n"
}

// codexResponseLocked is one provider response of p's open turn.
func (f *fakeExecutions) codexResponseLocked(p *fakeProcess, thread string) {
	if !f.codexUsage {
		return
	}
	f.threadResponses[thread]++
	f.threadLastTurn[thread] = p.turn
	f.pushLocked(p, "stdout", f.codexUsageLine(thread, p.turn, f.threadResponses[thread]))
}

// codexRepeatLocked is the stored sum a resumed thread repeats, once per
// process, under the last turn of the thread (none for a thread without
// usage).
func (f *fakeExecutions) codexRepeatLocked(p *fakeProcess, thread string) {
	if !f.codexUsage || p.repeated || f.threadResponses[thread] == 0 || f.usageRepeat == "none" {
		return
	}
	p.repeated = true
	// Earlier than any turn of this process (the fake numbers turns per process).
	f.pushLocked(p, "stdout", f.codexUsageLine(thread, "earlier-"+f.threadLastTurn[thread], f.threadResponses[thread]))
}

func newFakeExecutions() *fakeExecutions {
	f := &fakeExecutions{processes: map[string]*fakeProcess{}, claudeSessions: map[string]bool{}, incarnation: "runtime-1",
		threadResponses: map[string]int64{}, threadLastTurn: map[string]string{}, responseUsage: [4]int64{40, 8, 7, 2}}
	f.changed = make(chan struct{})
	return f
}

func (f *fakeExecutions) Create(ctx context.Context, request execution.CreateRequest) (execution.Record, error) {
	f.mu.Lock()
	f.createCalls++
	if block := f.blockCreate; block != nil {
		f.mu.Unlock()
		select {
		case <-block:
		case <-ctx.Done():
			return execution.Record{}, ctx.Err()
		}
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	for _, id := range f.order {
		if f.processes[id].record.IdempotencyKey == request.IdempotencyKey {
			if f.keyConflicts {
				return execution.Record{}, execution.ErrInvalidInput
			}
			return f.processes[id].record, nil
		}
	}
	if f.createRefusal != nil {
		if f.onRefusal != nil {
			f.onRefusal()
		}
		return execution.Record{}, f.createRefusal
	}
	id := fmt.Sprintf("exec-%d", len(f.order)+1)
	record := execution.Record{ID: id, OwnerID: request.OwnerID, SessionID: request.SessionID, IdempotencyKey: request.IdempotencyKey,
		Argv: append([]string(nil), request.Argv...), Agent: request.Agent, LiveInput: request.LiveInput, PeerKey: request.PeerKey, Status: execution.StateRunning,
		StartedAt: cloneTime(f.startedAt), DeadlineAt: cloneTime(request.DeadlineAt), WorkingDir: request.WorkingDir, RuntimeIncarnation: request.ExpectedIncarnation}
	process := &fakeProcess{record: record, hold: f.holdNewTurns}
	f.processes[id] = process
	f.order = append(f.order, id)
	if session := argValue(request.Argv, "--resume"); session != "" && !f.claudeSessions[session] {
		// Like the CLI (protocol probe): this result row, then exit 1.
		row, _ := json.Marshal(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "num_turns": 0,
			"session_id": session, "errors": []string{"No conversation found with session ID: " + session}})
		f.pushLocked(process, "stdout", string(row)+"\n")
		process.ended, process.exit, process.record.Status = true, 1, execution.StateFailed
		process.record.ResourceState = "drained"
		record = process.record // Create may answer after the exit
	}
	switch {
	case f.runtimeFull != "":
		process.ended, process.record.Status, process.record.Reason = true, execution.StateFailed, "start_rejected"
		process.record.StartRejectionCode, process.record.Failure = f.runtimeFull, "runtime capacity is exhausted"
		record = process.record
	case f.dispatchLost:
		process.record.Status = execution.StateDispatching
		record = process.record
	}
	if f.createEnded {
		process.ended, process.exit, process.record.Status = true, 1, execution.StateFailed
		process.record.ResourceState = "drained"
		if f.retainResources {
			process.record.ResourceState = "retained"
		}
		record = process.record
	}
	if hook := f.onCreate; hook != nil {
		f.mu.Unlock()
		hook(id)
		f.mu.Lock()
	}
	if f.lostCreateAcks > 0 {
		f.lostCreateAcks--
		return execution.Record{}, errors.New("persist execution: acknowledgement lost")
	}
	return record, nil
}

func (f *fakeExecutions) Get(_ context.Context, _, id string) (execution.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failGets[id] {
		return execution.Record{}, errors.New("runtime unreachable")
	}
	if record, ok := f.refreshed[id]; ok {
		return record, nil
	}
	if record, ok := f.others[id]; ok {
		return record, nil
	}
	p, ok := f.processes[id]
	if !ok {
		return execution.Record{}, execution.ErrNotFound
	}
	return p.record, nil
}

// List answers one page with every execution of the sandbox, as stored.
func (f *fakeExecutions) List(_ context.Context, _, sessionID, cursor string, _ int) (execution.Page, error) {
	f.mu.Lock()
	f.lists++
	list := f.list
	page := execution.Page{Executions: []execution.Record{}}
	for _, record := range f.others {
		if record.SessionID == sessionID {
			page.Executions = append(page.Executions, record)
		}
	}
	for _, id := range f.order {
		if record := f.processes[id].record; record.SessionID == sessionID {
			page.Executions = append(page.Executions, record)
		}
	}
	f.mu.Unlock()
	if list != nil {
		return list(cursor)
	}
	return page, nil
}

// Lookup is Get without its collapse of store failures: lookupFails makes
// that many lookups fail like an unreadable store.
func (f *fakeExecutions) Lookup(_ context.Context, _, id string) (execution.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupFails > 0 {
		f.lookupFails--
		return execution.Record{}, errors.New("execution store timeout")
	}
	p, ok := f.processes[id]
	if !ok {
		return execution.Record{}, execution.ErrNotFound
	}
	return p.record, nil
}

func (f *fakeExecutions) CancelFor(_ context.Context, _, id string, reason execution.CancelReason) error {
	f.mu.Lock()
	f.cancelReasons = append(f.cancelReasons, reason)
	if f.failCancels > 0 {
		f.failCancels--
		f.mu.Unlock()
		return errors.New("cancellation intent not persisted")
	}
	f.cancels = append(f.cancels, id)
	slow, hook := f.slowCancels, f.onCancel
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	if !slow {
		f.end(id, 143)
	}
	return nil
}

func (f *fakeExecutions) end(id string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.processes[id]
	if p == nil || p.ended {
		return
	}
	p.ended, p.exit = true, code
	p.record.OutputComplete = true
	p.record.Status = execution.StateSucceeded
	if code != 0 {
		p.record.Status = execution.StateFailed
	}
	p.record.ResourceState = "drained"
	if f.retainResources {
		p.record.ResourceState = "retained"
	}
	f.broadcastLocked()
}

// admit confirms the start of a dispatching execution; rejectDispatch
// rejects it before acceptance with code, as the runtime does when full.
func (f *fakeExecutions) admit(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.processes[id].record.Status = execution.StateRunning
	f.broadcastLocked()
}

func (f *fakeExecutions) rejectDispatch(id, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.processes[id]
	p.ended, p.record.Status, p.record.Reason = true, execution.StateFailed, "start_rejected"
	p.record.StartRejectionCode, p.record.Failure = code, "runtime capacity is exhausted"
	f.broadcastLocked()
}

func (f *fakeExecutions) ReleaseResources(_ context.Context, _, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, id)
	if p := f.processes[id]; p != nil && p.ended && !f.holdResources {
		p.record.ResourceState = "drained"
		f.broadcastLocked()
	}
	return nil
}

// LookupByIdempotencyKey finds the owner's execution of a sandbox by key,
// like execution.Service.
func (f *fakeExecutions) LookupByIdempotencyKey(_ context.Context, owner, sessionID, key string) (execution.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keyLookups++
	for _, id := range f.order {
		if record := f.processes[id].record; record.IdempotencyKey == key && record.OwnerID == owner && record.SessionID == sessionID {
			return record, nil
		}
	}
	return execution.Record{}, execution.ErrNotFound
}

// drain ends what a finished process left running.
func (f *fakeExecutions) drain(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.processes[id].record.ResourceState = "drained"
	f.broadcastLocked()
}

func (f *fakeExecutions) Input(_ context.Context, _, id string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inputCalls == nil {
		f.inputCalls = map[string]int{}
	}
	f.inputCalls[id]++
	p := f.processes[id]
	if p == nil || p.ended {
		return fmt.Errorf("%w: %w", execution.ErrInputNotDelivered, execution.ErrInputClosed)
	}
	if f.ambiguousClose[id] {
		return fmt.Errorf("%w: input_closed", execution.ErrInputClosed)
	}
	if f.refuseWrite != nil && f.refuseWrite(data) {
		return fmt.Errorf("%w: %w", execution.ErrInputNotDelivered, errors.New("input_backpressure"))
	}
	if f.ambiguousWrite != nil && f.ambiguousWrite(data) {
		p.inputs = append(p.inputs, append([]byte(nil), data...))
		return fmt.Errorf("receive runtime reply: %w", io.EOF)
	}
	if f.closedInputs[id] {
		return fmt.Errorf("%w: %w", execution.ErrInputNotDelivered, execution.ErrInputClosed)
	}
	if f.failInputs > 0 {
		f.failInputs--
		return fmt.Errorf("%w: %w", execution.ErrInputNotDelivered, errors.New("input_backpressure"))
	}
	if f.lostInputAcks > 0 {
		f.lostInputAcks--
		p.inputs = append(p.inputs, append([]byte(nil), data...))
		return fmt.Errorf("receive runtime reply: %w", io.EOF)
	}
	p.inputs = append(p.inputs, append([]byte(nil), data...))
	if p.record.Agent.Kind == "claude" {
		f.claudeLocked(p, data)
	} else {
		f.codexLocked(p, data)
	}
	f.broadcastLocked()
	return nil
}

// InputOnce resolves each input sequence of a process once, like the
// runtime agent (live-input-sequence.mjs).
func (f *fakeExecutions) InputOnce(ctx context.Context, _, id string, seq int64, data []byte) (bool, error) {
	f.mu.Lock()
	if hold := f.holdInputs; hold != nil {
		f.heldInputs++
		f.mu.Unlock()
		select {
		case <-hold:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		f.mu.Lock()
	}
	if f.inputCalls == nil {
		f.inputCalls = map[string]int{}
	}
	f.inputCalls[id]++
	if f.sequences == nil {
		f.sequences = map[string][]int64{}
	}
	f.sequences[id] = append(f.sequences[id], seq)
	notAttempted := func(cause error) error {
		return fmt.Errorf("%w: %w: %w", execution.ErrInputNotDelivered, execution.ErrInputNotAttempted, cause)
	}
	p := f.processes[id]
	switch {
	case f.ambiguousOnce[id]:
		f.mu.Unlock()
		return false, fmt.Errorf("receive runtime reply: %w", io.EOF)
	case f.plainRuntime:
		f.mu.Unlock()
		return false, fmt.Errorf("%w: %w", execution.ErrInputNotDelivered, execution.ErrInputOnceUnsupported)
	case p == nil || p.ended:
		f.mu.Unlock()
		return false, fmt.Errorf("%w: %w", execution.ErrInputNotDelivered, execution.ErrInputClosed)
	case f.forgetSequences:
		f.mu.Unlock()
		return false, fmt.Errorf("%w: input_unknown", execution.ErrInputNotDelivered)
	case seq < p.inputSeq:
		f.mu.Unlock()
		return false, errors.New("live input answer \"superseded\" is not usable")
	case seq == p.inputSeq && string(data) != p.inputData:
		f.mu.Unlock()
		return false, fmt.Errorf("%w: input_conflict", execution.ErrInputNotDelivered)
	case seq == p.inputSeq && p.inputResult == "attempted":
		f.mu.Unlock()
		return false, nil
	case seq == p.inputSeq:
		f.mu.Unlock()
		cause := execution.ErrInputBackpressure
		if p.inputResult == "input_closed" {
			cause = execution.ErrInputClosed
		}
		return false, notAttempted(cause)
	case f.closedInputs[id]:
		p.inputSeq, p.inputData, p.inputResult = seq, string(data), "input_closed"
		f.mu.Unlock()
		return false, notAttempted(execution.ErrInputClosed)
	case f.failInputs > 0:
		f.failInputs--
		p.inputSeq, p.inputData, p.inputResult = seq, string(data), "input_backpressure"
		f.mu.Unlock()
		return false, notAttempted(execution.ErrInputBackpressure)
	}
	p.inputSeq, p.inputData, p.inputResult = seq, string(data), "attempted"
	if f.ambiguousClose[id] {
		f.mu.Unlock()
		return false, nil // its write began as the input closed: attempted
	}
	f.inputCalls[id]-- // counted once
	f.mu.Unlock()
	// The write itself, like a plain one (lost answers, the provider).
	err := f.Input(context.Background(), "", id, data)
	return err == nil, err
}

func (f *fakeExecutions) ReplyPeer(_ context.Context, _, id, requestID string, decision execution.PeerDecision) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.processes[id]
	p.replies = append(p.replies, decision)
	p.replied = append(p.replied, requestID)
	return true, nil
}

// RuntimeHas answers for the sandbox's runtime: every optional capability
// unless the sandbox is named in without; capabilityErrs fail that many
// asks first.
func (f *fakeExecutions) RuntimeHas(_ context.Context, _, sessionID, capability string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.capabilityAsks = append(f.capabilityAsks, sessionID+" "+capability)
	if f.capabilityErrs > 0 {
		f.capabilityErrs--
		return false, errors.New("runtime bridge is unavailable")
	}
	return !f.without[sessionID], nil
}

// sendToSandbox simulates the runtime appending a send_to_sandbox request.
func (f *fakeExecutions) sendToSandbox(id, requestID, sandbox, text string) {
	encoded, _ := json.Marshal(map[string]any{"type": "sandbox.send", "peer_request_id": requestID, "deadline_at": f.now().Add(30 * time.Second), "sandbox": sandbox, "text": text})
	f.push(id, "peer", string(encoded))
}

// listSandboxes simulates the runtime appending a list_sandboxes request.
func (f *fakeExecutions) listSandboxes(id, requestID string) {
	encoded, _ := json.Marshal(map[string]any{"type": "sandbox.list", "peer_request_id": requestID, "deadline_at": f.now().Add(30 * time.Second)})
	f.push(id, "peer", string(encoded))
}

func (f *fakeExecutions) Stream(ctx context.Context, _, id string, after uint64, emit func(execution.StreamFrame) error) error {
	f.mu.Lock()
	if f.streamCalls == nil {
		f.streamCalls, f.streamAfter = map[string]int{}, map[string][]uint64{}
	}
	f.streamCalls[id]++
	f.streamAfter[id] = append(f.streamAfter[id], after)
	breaks := f.breaks // a stream breaks at a reconnect after it began
	if f.dropStreams > 0 {
		f.dropStreams--
		f.mu.Unlock()
		return errors.New("runtime connection lost")
	}
	if f.fatalStreams > 0 {
		f.fatalStreams--
		f.mu.Unlock()
		return &execution.StreamError{Code: "runtime_identity_changed", ID: id}
	}
	if detach := f.detach; detach != nil {
		f.mu.Unlock()
		select {
		case <-detach:
		case <-ctx.Done():
			return ctx.Err()
		}
		f.mu.Lock()
	}
	// Like execution.Stream: a state frame (terminal already when the process
	// ended), the backlog, caught_up, live output, and a terminal frame.
	state := execution.StreamState{ID: id, Status: execution.StateRunning, RuntimeIncarnation: f.incarnation}
	if p := f.processes[id]; p.ended {
		exit := p.exit
		state.Status, state.OutputComplete, state.ExitCode, state.ResourceState = p.record.Status, true, &exit, p.record.ResourceState
		state.Reason, state.StartRejectionCode = p.record.Reason, p.record.StartRejectionCode
	}
	hold := f.holdCaughtUp
	f.mu.Unlock()
	if err := emit(execution.StreamFrame{Kind: "state", State: &state}); err != nil {
		return err
	}
	caught := false
	f.mu.Lock()
	for {
		p := f.processes[id]
		// Re-read after every emit: events appended meanwhile have already
		// broadcast their change.
		for index := slices.IndexFunc(p.events, func(e execution.Event) bool { return e.Sequence > after }); index >= 0; index = slices.IndexFunc(p.events, func(e execution.Event) bool { return e.Sequence > after }) {
			event := p.events[index]
			gap, missing := p.gaps[index]
			missing = missing && after < gap.MissingThrough // a tail gap may be read already
			after = event.Sequence
			f.mu.Unlock()
			if missing {
				if err := emit(execution.StreamFrame{Kind: "gap", Gap: &gap}); err != nil {
					return err
				}
			}
			if err := emit(execution.StreamFrame{Kind: "output", Output: &event}); err != nil {
				return err
			}
			f.mu.Lock()
			p = f.processes[id]
		}
		if gap, missing := p.gaps[len(p.events)]; missing && after < gap.MissingThrough {
			// Lost output at the tail: no output follows it yet.
			after = gap.MissingThrough
			f.mu.Unlock()
			if err := emit(execution.StreamFrame{Kind: "gap", Gap: &gap}); err != nil {
				return err
			}
			// Output appended during the emit has already broadcast.
			f.mu.Lock()
			continue
		}
		if until := f.backlogUntil; !caught && until != nil {
			select {
			case <-until:
			default:
				wait := f.changed
				f.mu.Unlock()
				select {
				case <-wait:
				case <-until:
				case <-ctx.Done():
					return ctx.Err()
				}
				f.mu.Lock()
				continue
			}
		}
		if !caught {
			f.mu.Unlock()
			if hold != nil {
				select {
				case <-hold:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if err := emit(execution.StreamFrame{Kind: "caught_up", State: &state}); err != nil {
				return err
			}
			caught = true
			f.mu.Lock()
			continue
		}
		if p.ended {
			exit := p.exit
			state := execution.StreamState{ID: id, Status: p.record.Status, OutputComplete: true, ExitCode: &exit, RuntimeIncarnation: f.incarnation, ResourceState: p.record.ResourceState,
				Reason: p.record.Reason, StartRejectionCode: p.record.StartRejectionCode, StartedAt: cloneTime(p.record.StartedAt)}
			f.mu.Unlock()
			return emit(execution.StreamFrame{Kind: "terminal", State: &state})
		}
		if ctx.Err() != nil {
			f.mu.Unlock()
			return ctx.Err()
		}
		if f.breaks != breaks {
			// A reconnect while this stream emitted: its wake went to the
			// channel before the one waited on now.
			f.mu.Unlock()
			return errors.New("runtime connection lost")
		}
		wait := f.changed
		f.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		f.mu.Lock()
		if f.breaks != breaks {
			f.mu.Unlock()
			return errors.New("runtime connection lost")
		}
	}
}

// reconnect ends every running stream with a transient error; the readers
// attach again to a runtime of the given incarnation.
func (f *fakeExecutions) reconnect(incarnation string) {
	f.mu.Lock()
	f.breaks, f.incarnation = f.breaks+1, incarnation
	f.broadcastLocked()
	f.mu.Unlock()
}

// broadcastLocked wakes every waiting stream; f.mu is held.
func (f *fakeExecutions) broadcastLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// fakeRuntimeOutputChunk matches the execution journal's stdout chunk size.
const fakeRuntimeOutputChunk = 128 << 10

// Oversized rows contain many identical runtime chunks. Reuse their wire
// representation while still sending every chunk through the journal.
var paddingChunk = strings.Repeat("x", fakeRuntimeOutputChunk)
var encodedPaddingChunk = sync.OnceValue(func() string {
	return base64.StdEncoding.EncodeToString([]byte(paddingChunk))
})

func (f *fakeExecutions) pushLocked(p *fakeProcess, stream string, line string) {
	var data string
	if line == paddingChunk {
		data = encodedPaddingChunk()
	} else {
		data = base64.StdEncoding.EncodeToString([]byte(line))
	}
	p.seq++
	p.events = append(p.events, execution.Event{Sequence: p.seq, Stream: stream, Data: data, Encoding: "base64"})
}

// lose makes the journal drop the next n sequences: a reader learns of them
// as one gap before the event that follows.
func (f *fakeExecutions) lose(id string, n uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.processes[id]
	if p.gaps == nil {
		p.gaps = map[int]execution.StreamGap{}
	}
	p.gaps[len(p.events)] = execution.StreamGap{MissingFrom: p.seq + 1, MissingThrough: p.seq + n, Reason: "retention_expired"}
	p.seq += n
	f.broadcastLocked()
}

func (f *fakeExecutions) push(id, stream, line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushLocked(f.processes[id], stream, line)
	f.broadcastLocked()
}

// sendToPeer simulates the runtime appending a send_to_peer request.
func (f *fakeExecutions) sendToPeer(id, requestID, text string) {
	encoded, _ := json.Marshal(map[string]any{"type": "peer.request", "peer_request_id": requestID, "deadline_at": f.now().Add(time.Minute), "text": text})
	f.push(id, "peer", string(encoded))
}

// A Claude process replays each stdin message (the delivered receipt) and
// answers it in one turn.
func (f *fakeExecutions) claudeLocked(p *fakeProcess, data []byte) {
	var message map[string]any
	_ = json.Unmarshal(bytes.TrimSpace(data), &message)
	session := argValue(p.record.Argv, "--session-id") + argValue(p.record.Argv, "--resume")
	if message["type"] == "control_request" {
		f.claudeControlLocked(p, session, message)
		return
	}
	uuid, _ := message["uuid"].(string)
	if p.queueInput && (p.claudeOpen != "" || p.claudeOwn) {
		// Received, and run once the held turn ends (probe
		// interrupt_with_queued_message).
		queued, _ := json.Marshal(map[string]any{"type": "command_lifecycle", "command_uuid": uuid, "state": "queued", "session_id": session})
		f.pushLocked(p, "stdout", string(queued)+"\n")
		p.claudeQueue = append(p.claudeQueue, append([]byte(nil), data...))
		return
	}
	f.claudeSessions[session] = true
	p.turns++
	p.claudeScope = []string{uuid}
	// Like the live CLI (testdata/protocol): an init row names each turn and
	// the messages it consumes, the replay acknowledges the message, and the
	// result closes the turn with its figures.
	row := func(fields map[string]any) {
		fields["session_id"] = session
		encoded, _ := json.Marshal(fields)
		f.pushLocked(p, "stdout", string(encoded)+"\n")
	}
	init := map[string]any{"type": "system", "subtype": "init", "uuid": fmt.Sprintf("init-%d", p.turns), "user_message_uuids": []string{uuid}}
	if model, ok := f.reported["model"]; ok {
		init["model"] = model
	}
	row(init)
	row(map[string]any{"type": "user", "uuid": uuid, "message": message["message"], "parent_tool_use_id": nil, "isReplay": true})
	row(map[string]any{"type": "assistant", "uuid": fmt.Sprintf("assistant-%d", p.turns), "message": map[string]any{"content": []any{
		map[string]any{"type": "text", "text": "claude answer"}, map[string]any{"type": "tool_use", "id": "tu1", "name": "Bash", "input": map[string]any{"command": "ls"}}}}})
	row(map[string]any{"type": "user", "uuid": "tool-row", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": "file.txt"}}}})
	if p.hold {
		end, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "uuid": fmt.Sprintf("result-%d", p.turns),
			"user_message_uuids": []string{uuid}, "session_id": session, "model_usage_since_last_result": map[string]any{"claude-opus-5-5": map[string]any{"costUSD": 0.01}},
			"usage": map[string]any{"input_tokens": 24, "output_tokens": 10, "cache_read_input_tokens": 300, "cache_creation_input_tokens": 12}})
		p.claudeOpen, p.claudeEnd = uuid, string(end)+"\n"
		return
	}
	row(map[string]any{"type": "result", "subtype": "success", "is_error": false, "uuid": fmt.Sprintf("result-%d", p.turns), "duration_ms": 1200,
		"total_cost_usd": 0.01 * float64(p.turns), "model_usage_since_last_result": map[string]any{"claude-opus-5-5": map[string]any{"costUSD": 0.01}},
		"usage": map[string]any{"input_tokens": 24, "output_tokens": 10, "cache_read_input_tokens": 300, "cache_creation_input_tokens": 12}, "user_message_uuids": []string{uuid}, "terminal_reason": "completed"})
}

// claudeControlLocked answers a Claude interrupt like the CLI (probes
// cancel_during_tool, cancel_turn_of_its_own, late_interrupt): a held turn
// is stopped (its result error_during_execution) when the interrupt names a
// message of the latest turn a message opened, and spared otherwise; with
// no turn the CLI is idle. What it had queued runs next.
func (f *fakeExecutions) claudeControlLocked(p *fakeProcess, session string, message map[string]any) {
	id, _ := message["request_id"].(string)
	request, _ := message["request"].(map[string]any)
	if request["subtype"] != "interrupt" || f.silent["interrupt"] {
		return
	}
	named, _ := request["for_user_message_uuids"].([]any)
	f.interrupts = append(f.interrupts, fmt.Sprint(named))
	running := p.claudeOpen != "" || p.claudeOwn
	disposition := "idle"
	if f.interruptError {
		answer, _ := json.Marshal(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": id, "error": "interrupt failed"}})
		f.interruptLocked(p, string(answer)+"\n", "")
		return
	}
	if running {
		disposition = "spared"
		if f.interruptUnselected || slices.ContainsFunc(named, func(uuid any) bool { return slices.Contains(p.claudeScope, fmt.Sprint(uuid)) }) {
			disposition = "stopped"
		}
	}
	queued := []string{}
	for _, data := range p.claudeQueue {
		var waiting struct {
			UUID string `json:"uuid"`
		}
		_ = json.Unmarshal(data, &waiting)
		queued = append(queued, waiting.UUID)
	}
	response := map[string]any{"subtype": "success", "request_id": id, "response": map[string]any{"turn": disposition, "still_queued": queued}}
	switch {
	case f.interruptMalformed:
		response["subtype"] = "accepted_later"
	case f.interruptUnselected:
		response["response"] = map[string]any{"still_queued": queued}
	}
	answer, _ := json.Marshal(map[string]any{"type": "control_response", "response": response})
	end := ""
	if disposition == "stopped" {
		result := map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "uuid": "result-interrupted", "session_id": session}
		if p.claudeOpen != "" {
			result["user_message_uuids"] = []string{p.claudeOpen}
		}
		encoded, _ := json.Marshal(result)
		end = string(encoded) + "\n"
		p.claudeOpen, p.claudeEnd, p.claudeOwn = "", "", false
	}
	f.interruptLocked(p, string(answer)+"\n", end)
	if disposition == "stopped" && !f.interruptSplit {
		f.claudeDrainLocked(p)
	}
}

// claudeDrainLocked runs the messages the fake CLI queued behind a turn
// that ended, each as the next turn.
func (f *fakeExecutions) claudeDrainLocked(p *fakeProcess) {
	for len(p.claudeQueue) > 0 && p.claudeOpen == "" && !p.claudeOwn {
		next := p.claudeQueue[0]
		p.claudeQueue = p.claudeQueue[1:]
		f.claudeLocked(p, next)
	}
}

// ownClaudeTurn opens a held turn the CLI starts on its own (for a
// background task that ended): an init row that names no message.
func (h *harness) ownClaudeTurn(id, turn string) {
	h.t.Helper()
	h.executions.mu.Lock()
	p := h.executions.processes[id]
	p.claudeOwn = true
	session := argValue(p.record.Argv, "--session-id") + argValue(p.record.Argv, "--resume")
	h.executions.pushLocked(p, "stdout", `{"type":"system","subtype":"init","uuid":"`+turn+`","session_id":"`+session+`"}`+"\n")
	h.executions.broadcastLocked()
	h.executions.mu.Unlock()
	h.eventually("turn of its own", func() bool {
		a := h.snapshot().View(Primary)
		return a.State == AgentWorking && a.TurnID == turn && a.TurnKind == turnBackground
	})
}

// interruptLocked pushes an interrupt's answer and its turn's end in the
// order the fault asks, the second held back when it splits them.
func (f *fakeExecutions) interruptLocked(p *fakeProcess, answer, end string) {
	first, second := answer, end
	if f.interruptEndFirst && end != "" {
		first, second = end, answer
	}
	f.pushLocked(p, "stdout", first)
	if f.interruptSplit {
		p.interruptRest = second
		return
	}
	if second != "" {
		f.pushLocked(p, "stdout", second)
	}
}

// flushInterrupt pushes the held half of a split interrupt of execution id.
func (h *harness) flushInterrupt(id string) {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	p := h.executions.processes[id]
	if p.interruptRest != "" {
		h.executions.pushLocked(p, "stdout", p.interruptRest)
		p.interruptRest = ""
	}
	if p.record.Agent.Kind == "claude" {
		h.executions.claudeDrainLocked(p)
	}
	h.executions.broadcastLocked()
}

// releaseClaudeTurn ends the held Claude turn of execution id on its own.
func (h *harness) releaseClaudeTurn(id string) {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	p := h.executions.processes[id]
	if p.claudeEnd != "" {
		h.executions.pushLocked(p, "stdout", p.claudeEnd)
		p.claudeOpen, p.claudeEnd = "", ""
	}
	h.executions.claudeDrainLocked(p)
	h.executions.broadcastLocked()
}

// A Codex app-server: JSON-RPC answers plus turn notifications.
func (f *fakeExecutions) codexLocked(p *fakeProcess, data []byte) {
	var request struct {
		ID     *int64          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &request) != nil || request.ID == nil {
		return
	}
	respond := func(result any) {
		encoded, _ := json.Marshal(map[string]any{"id": *request.ID, "result": result})
		f.pushLocked(p, "stdout", string(encoded)+"\n")
	}
	fail := func(message string) {
		encoded, _ := json.Marshal(map[string]any{"id": *request.ID, "error": map[string]any{"code": -32600, "message": message}})
		f.pushLocked(p, "stdout", string(encoded)+"\n")
	}
	if refusal, refused := f.refuse[request.Method]; refused {
		encoded, _ := json.Marshal(map[string]any{"id": *request.ID, "error": refusal})
		f.pushLocked(p, "stdout", string(encoded)+"\n")
		return
	}
	var params struct {
		ThreadID       string `json:"threadId"`
		ExpectedTurnID string `json:"expectedTurnId"`
	}
	_ = json.Unmarshal(request.Params, &params)
	if f.silent[request.Method] {
		return
	}
	switch request.Method {
	case "initialize":
		if f.failInitialize {
			fail("initialize refused")
			return
		}
		respond(map[string]any{"userAgent": "fake"})
	case "thread/start", "thread/resume":
		thread := "thread-1"
		if request.Method == "thread/resume" {
			thread = params.ThreadID
		}
		p.thread = thread
		answer := map[string]any{"thread": map[string]any{"id": thread}}
		for name, value := range f.reported {
			answer[name] = value
		}
		var resume struct {
			ExcludeTurns bool `json:"excludeTurns"`
		}
		_ = json.Unmarshal(request.Params, &resume)
		if request.Method == "thread/resume" && f.resumeTurns > 0 && !resume.ExcludeTurns {
			answer["thread"] = map[string]any{"id": thread, "turns": []any{map[string]any{"id": "turn-0", "text": strings.Repeat("x", f.resumeTurns)}}}
			encoded, _ := json.Marshal(map[string]any{"id": *request.ID, "result": answer})
			line := string(encoded) + "\n"
			for len(line) > 0 {
				chunk := line[:min(len(line), fakeRuntimeOutputChunk)]
				f.pushLocked(p, "stdout", chunk)
				line = line[len(chunk):]
			}
			return
		}
		respond(answer)
		switch {
		case request.Method == "thread/start" && f.codexUsage && f.threadStartedLost:
			// Its thread/started is in output the runtime no longer holds.
			if p.gaps == nil {
				p.gaps = map[int]execution.StreamGap{}
			}
			p.gaps[len(p.events)] = execution.StreamGap{MissingFrom: p.seq + 1, MissingThrough: p.seq + 1, Reason: "retention_expired"}
			p.seq++
		case request.Method == "thread/start" && f.codexUsage:
			f.pushLocked(p, "stdout", fmt.Sprintf(`{"method":"thread/started","params":{"thread":{"id":%q}}}`+"\n", thread))
		case request.Method == "thread/resume" && f.usageRepeat == "":
			f.codexRepeatLocked(p, thread)
		}
	case "turn/start":
		if p.turn != "" {
			fail("a turn is already running")
			return
		}
		if f.usageRepeat == "turn_start" {
			f.codexRepeatLocked(p, p.codexThread())
		}
		p.turns++
		p.turn = fmt.Sprintf("turn-%d", p.turns)
		respond(map[string]any{"turn": map[string]any{"id": p.turn}})
		f.pushLocked(p, "stdout", fmt.Sprintf(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":%q}}}`+"\n", p.codexThread(), p.turn))
		if f.usageRepeat == "late" {
			f.codexRepeatLocked(p, p.codexThread())
		}
		f.codexResponseLocked(p, p.codexThread())
		f.pushLocked(p, "stdout", `{"method":"item/started","params":{"item":{"id":"c1","type":"commandExecution","command":"git diff","status":"inProgress"}}}`+"\n")
		f.pushLocked(p, "stdout", `{"method":"item/completed","params":{"item":{"id":"c1","type":"commandExecution","command":"git diff","status":"completed","exitCode":0,"aggregatedOutput":"diff"}}}`+"\n")
		f.pushLocked(p, "stdout", `{"method":"item/completed","params":{"item":{"id":"m1","type":"agentMessage","text":"codex answer"}}}`+"\n")
		if !p.hold {
			f.completeTurnLocked(p)
		}
	case "thread/backgroundTerminals/list":
		if answer, ok := f.terminals[p.record.ID]; ok {
			respond(answer)
			return
		}
		respond(map[string]any{"data": []any{}, "nextCursor": nil})
	case "turn/steer":
		// The refusals of the real app-server (protocol probe).
		if p.turn == "" {
			fail("no active turn to steer")
			return
		}
		if params.ExpectedTurnID != p.turn {
			fail(fmt.Sprintf("expected active turn id `%s` but found `%s`", params.ExpectedTurnID, p.turn))
			return
		}
		respond(map[string]any{"turnId": p.turn})
	case codexInjectMethod:
		// 0.174.0 (probe inject): {} once the items are in the thread.
		respond(map[string]any{})
	case "turn/interrupt":
		// 0.166.0 (probe interrupt): {} also for an ended turn, and whatever
		// turn is active then is interrupted.
		var target struct {
			TurnID string `json:"turnId"`
		}
		_ = json.Unmarshal(request.Params, &target)
		f.interrupts = append(f.interrupts, target.TurnID)
		var result any = map[string]any{}
		if f.interruptMalformed {
			result = true
		}
		answer, _ := json.Marshal(map[string]any{"id": *request.ID, "result": result})
		end := ""
		if p.turn != "" {
			end = fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"status":"interrupted"}}}`+"\n", p.codexThread(), p.turn)
			p.turn = ""
		}
		f.interruptLocked(p, string(answer)+"\n", end)
	}
}

// refusedThreadStart is the refusal of every thread/start: a Codex start
// that fails finally (thread_failed), never retried.
func refusedThreadStart() map[string]map[string]any {
	return map[string]map[string]any{"thread/start": {"code": -32600, "message": "thread refused"}}
}

// codexThread is the thread a Codex process's notifications name.
func (p *fakeProcess) codexThread() string {
	if p.thread == "" {
		return "thread-1"
	}
	return p.thread
}

func (f *fakeExecutions) completeTurnLocked(p *fakeProcess) {
	f.pushLocked(p, "stdout", fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"status":"completed"}}}`+"\n", p.codexThread(), p.turn))
	p.turn = ""
}

func (f *fakeExecutions) process(id string) fakeProcess {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := *f.processes[id]
	p.inputs = append([][]byte(nil), p.inputs...)
	p.replies = append([]execution.PeerDecision(nil), p.replies...)
	return p
}

// ---- harness ----

type harness struct {
	t          *testing.T
	repo       *memoryRepository
	sandboxes  *fakeSandboxes
	executions *fakeExecutions
	service    *Service
	pair       Conversation
	clock      *testClock
	// logger, when set, is the log of every service the harness makes.
	logger *slog.Logger
	// questions, when set, is the question store of every service.
	questions   QuestionStore
	answerCheck AnswerCheck
	// mergeRequests, when set, is the GitLab of every service. No watch runs:
	// tests read it themselves.
	mergeRequests, pullRequests MergeRequests
}

// useLogger makes the service log as JSON into logs, through a Manager
// restart.
func (h *harness) useLogger(logs *lockedBuffer) {
	h.t.Helper()
	h.logger = slog.New(slog.NewJSONHandler(logs, nil))
	h.restart()
}

func (h *harness) useProductionLogger(logs *lockedBuffer) {
	h.t.Helper()
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Component: "manager"}, logs)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { exporter.Close() })
	h.logger = logger
	h.restart()
}

// lockedBuffer is a log destination the runner and a test share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// records decodes every JSON log record written so far.
func (b *lockedBuffer) records(t *testing.T) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *testClock) Add(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

// catalogModel is the first model V1 offers for an agent kind.
func catalogModel(kind string) string {
	agent, _ := agents.Lookup(kind)
	return agent.Models[0].ID
}

func newHarness(t *testing.T, primary, peer string) *harness {
	t.Helper()
	h := newBareHarness(t)
	p, err := h.service.Create(context.Background(), h.createRequest(primary, peer))
	if err != nil {
		t.Fatal(err)
	}
	h.pair = p
	h.startParticipants()
	h.waitAgents(AgentReady, AgentReady)
	// Settled: each stream read its backlog and published that.
	h.attached(Primary)
	h.attached(Peer)
	return h
}

// startParticipants starts every participant that waits for its first
// message (lazy start), as its first message would: most tests begin with
// running processes.
func (h *harness) startParticipants() {
	h.t.Helper()
	h.eventually("active", func() bool { return h.snapshot().Status == StatusActive })
	h.onRunner(func(r *runner) {
		for _, role := range r.conv.Roles() {
			if a := r.conv.Participant(role); a.State == AgentIdle && a.Generation == 0 {
				r.startAgent(role, false, AgentStarting, "started_for_input")
			}
		}
	})
}

// newBareHarness has a running service and no pair yet.
func newBareHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, repo: newMemoryRepository(), sandboxes: &fakeSandboxes{ready: true}, executions: newFakeExecutions(), clock: &testClock{now: time.Now().UTC()}}
	h.executions.now = h.clock.Now
	h.service = h.newService()
	t.Cleanup(func() { h.service.Close() })
	return h
}

func (h *harness) createRequest(primary, peer string) CreateRequest {
	return CreateRequest{OwnerID: "owner", IdempotencyKey: "key-1", ProfileID: "profile", ProfileRevision: 1,
		Primary: AgentSpec{Kind: primary, Model: catalogModel(primary), Effort: "high"}, Peer: &AgentSpec{Kind: peer, Model: catalogModel(peer), Effort: "medium"}}
}

func (h *harness) newService() *Service {
	s := NewService(h.repo, h.sandboxes, h.executions, h.logger)
	s.now = h.clock.Now
	s.mergeWatches = mergeWatches(h.mergeRequests, h.pullRequests)
	if h.questions != nil {
		s.SetQuestionStore(h.questions)
		s.SetAnswerCheck(h.answerCheck)
	}
	return s
}

func (h *harness) snapshot() Conversation {
	p, err := h.service.Get(context.Background(), "owner", h.pair.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) eventually(what string, condition func() bool) {
	h.t.Helper()
	h.within(5*time.Second, what, condition)
}

// within is eventually with its own bound, for what must happen before a
// housekeeping tick (housekeepingPeriod) could make it happen.
func (h *harness) within(bound time.Duration, what string, condition func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(bound)
	for !condition() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; events:\n%s", what, h.describeEvents())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *harness) waitAgents(primary, peer AgentState) {
	h.t.Helper()
	h.eventually(fmt.Sprintf("agents %s/%s", primary, peer), func() bool {
		p := h.snapshot()
		return p.Participant(Primary).State == primary && p.Participant(Peer).State == peer
	})
}

// A save writes state before publishing its events. Wait only through the
// snapshot seen here: a live conversation can keep an already published
// outbox until its next save. Tests that refuse inserts need the partial log.
func (h *harness) events() []Event {
	id := h.pair.ID
	h.repo.mu.Lock()
	c := h.repo.pairs[id]
	wait := len(c.Outbox) != 0 && h.repo.failEvent == nil
	h.repo.mu.Unlock()
	events := h.eventsNow()
	if wait && (len(events) == 0 || events[len(events)-1].Seq < c.EventSeq) {
		h.eventually("events of the saved conversation", func() bool {
			end, _ := h.repo.ConversationEventsEnd(context.Background(), id)
			return end >= c.EventSeq
		})
		return h.eventsNow()
	}
	return events
}

// eventsNow also works inside the runner and when reporting a timeout.
func (h *harness) eventsNow() []Event {
	events, _ := h.repo.ConversationEventsAfter(context.Background(), h.pair.ID, 0, 100000)
	return events
}

func (h *harness) eventsOf(kind string) []Event {
	var result []Event
	for _, e := range h.events() {
		if e.Type == kind {
			result = append(result, e)
		}
	}
	return result
}

func (h *harness) describeEvents() string {
	var b strings.Builder
	for _, e := range h.eventsNow() {
		fmt.Fprintf(&b, "%d %s %s %v\n", e.Seq, e.Type, e.Role, e.Data)
	}
	return b.String()
}

func (h *harness) executionOf(role Role) string { return h.snapshot().View(role).ExecutionID }

func (h *harness) runner() *runner { return h.service.runner(h.pair.ID) }

func (h *harness) onRunner(fn func(r *runner)) {
	h.t.Helper()
	r := h.runner()
	if err := r.call(context.Background(), func() error { fn(r); return nil }); err != nil {
		h.t.Fatal(err)
	}
}

func base64Encode(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

// stored reads the pair as the repository holds it.
func (h *harness) stored() Conversation {
	h.t.Helper()
	p, err := h.repo.ConversationByID(context.Background(), h.pair.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) fault(apply func(m *memoryRepository, f *fakeExecutions)) {
	h.repo.mu.Lock()
	h.executions.mu.Lock()
	apply(h.repo, h.executions)
	h.executions.mu.Unlock()
	h.repo.mu.Unlock()
}

func (h *harness) ended(ids ...string) bool {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	for _, id := range ids {
		if !h.executions.processes[id].ended {
			return false
		}
	}
	return true
}

// acceptMessage stores a user message's payload and its accepted entry in
// the runner's memory (unsaved), as admission would, and returns its ID.
func acceptMessage(r *runner, to Role, text string) string {
	id := newMessageID()
	payload := MessagePayload{ConversationID: r.conv.ID, MessageID: id, Ref: "test", To: to, Delivery: DeliverySteer, Text: text, CreatedAt: r.now()}
	if _, err := r.service.repository.InsertMessagePayload(context.Background(), payload); err != nil {
		panic(err)
	}
	r.conv.MessageSeq++
	r.conv.Inbox = append(r.conv.Inbox, InboxEntry{ID: id, To: to, Seq: r.conv.MessageSeq, State: MessageAccepted, Revision: 1,
		PayloadRef: payload.Ref, Delivery: DeliverySteer, Bytes: len(text), AcceptedAt: r.now()})
	r.dirty = true
	return id
}

func (m *memoryRepository) HistorySession(ctx context.Context, ownerID, id string) (string, error) {
	pair, err := m.ConversationByID(ctx, id)
	if err != nil {
		return "", err
	}
	if pair.OwnerID != ownerID {
		return "", ErrNotFound
	}
	return pair.SessionID, nil
}

func (m *memoryRepository) ConversationsOn(_ context.Context, ownerID, sessionID string) ([]HistoryConversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := []HistoryConversation{}
	for _, pair := range m.pairs {
		if pair.OwnerID == ownerID && pair.SessionID == sessionID {
			items = append(items, HistoryConversation{ID: pair.ID, Status: pair.Status, CreatedAt: pair.CreatedAt, Canonical: pair.LaunchSession == sessionID})
		}
	}
	slices.SortFunc(items, func(a, b HistoryConversation) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return items, nil
}

func (m *memoryRepository) ConversationHistoryWindow(_ context.Context, id string, query HistoryQuery) (HistoryWindow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	window := HistoryWindow{Floor: m.floors[id], PublishedThrough: m.floors[id]}
	for _, event := range m.events[id] {
		window.PublishedThrough = max(window.PublishedThrough, event.Seq)
		if event.Seq > window.Floor && (query.After == nil || event.Seq > *query.After) && (query.Before == nil || event.Seq < *query.Before) {
			window.Events = append(window.Events, event)
		}
	}
	slices.SortFunc(window.Events, func(a, b Event) int {
		if query.After == nil {
			return cmp.Compare(b.Seq, a.Seq)
		}
		return cmp.Compare(a.Seq, b.Seq)
	})
	window.Events = window.Events[:min(query.Limit, len(window.Events))]
	if query.ContextLimit > 0 && len(window.Events) > 0 {
		first := min(window.Events[0].Seq, window.Events[len(window.Events)-1].Seq)
		for _, event := range m.events[id] {
			if event.Seq > window.Floor && event.Seq < first {
				window.Context = append(window.Context, event)
			}
		}
		slices.SortFunc(window.Context, func(a, b Event) int { return cmp.Compare(b.Seq, a.Seq) })
		window.Context = window.Context[:min(len(window.Context), query.ContextLimit)]
	}
	return window, nil
}
