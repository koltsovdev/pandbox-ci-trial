package workspace

import (
	"context"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	// sessionConversationTimeout bounds one batch of sidebar metadata reads.
	sessionConversationTimeout = time.Second
	// sessionModeRetryLimit is the number of activity ticks that retry a
	// failed inventory metadata read before the next full load.
	sessionModeRetryLimit = 2
)

type sessionConversationRead struct {
	values map[string]SessionConversation
	err    error
}

type sessionModeRead struct {
	superseded bool
	ids        []string // scoped read only, for recovery if a superseding load fails
}

func (m *Manager) readConversationBatch(ctx context.Context, source SessionConversationSource, ownerID string, ids []string) sessionConversationRead {
	readCtx, cancel := context.WithTimeout(ctx, sessionConversationTimeout)
	defer cancel()
	m.observeSourceRead()
	values, err := source.SessionConversations(readCtx, ownerID, ids)
	return sessionConversationRead{values: values, err: err}
}

func (m *Manager) readSessionConversations(ctx context.Context, ownerID string, records []session.Record) <-chan sessionConversationRead {
	source, ok := m.source.(SessionConversationSource)
	if !ok {
		return nil
	}
	var ids []string
	for _, record := range records {
		if record.IsHeadless() && record.Status != session.StateDeleted {
			ids = append(ids, record.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	done := make(chan sessionConversationRead, 1)
	go func() {
		done <- m.readConversationBatch(ctx, source, ownerID, ids)
	}()
	return done
}

func applySessionConversations(snapshot *Snapshot, previous Snapshot, pending <-chan sessionConversationRead) {
	if pending == nil {
		return
	}
	read := <-pending
	snapshot.sessionModesPending = read.err != nil
	if read.err != nil {
		// A transient failure must not remove the known mode of a sandbox
		// from the owner's filtered list.
		read.values = make(map[string]SessionConversation, len(previous.Sessions))
		for _, old := range previous.Sessions {
			value := SessionConversation{Mode: old.SessionMode, Integration: old.SessionIntegration, AsksQuestions: old.AsksQuestions,
				OpenQuestions: old.OpenQuestions, ServiceControlled: old.ServiceControlled,
				UnreadConversationID: old.unreadConversationID, Unread: old.Unread, FirstUnreadSeq: old.FirstUnreadSeq, UnreadUnknown: old.unreadUnknown}
			if old.LastActivityAt != nil {
				value.ActivityAt = *old.LastActivityAt
			}
			read.values[old.ID] = value
		}
	}
	keepUnread(snapshot, previous)
	applySessionModes(snapshot, read)
}

func applySessionModes(snapshot *Snapshot, read sessionConversationRead) {
	for i := range snapshot.Sessions {
		if value := &snapshot.Sessions[i]; hasConversationMetadata(*value) {
			applySessionConversation(value, read)
		}
	}
}

func hasConversationMetadata(value Session) bool {
	return value.LaunchMode == session.LaunchHeadless && value.Status != session.StateDeleted
}

func applySessionConversation(value *Session, read sessionConversationRead) {
	value.ConversationActivity, value.ExecutionObservation = nil, nil
	if read.err != nil {
		value.ConversationActivity = &ConversationActivity{}
		if read.values == nil {
			return
		}
	}
	metadata, found := read.values[value.ID]
	value.ServiceControlled = metadata.ServiceControlled
	value.LastActivityAt, value.AsksQuestions, value.OpenQuestions = nil, metadata.AsksQuestions, metadata.OpenQuestions
	if value.unreadUnknown = metadata.UnreadUnknown; !value.unreadUnknown {
		value.unreadConversationID = metadata.UnreadConversationID
		value.Unread, value.FirstUnreadSeq = metadata.Unread, metadata.FirstUnreadSeq
	} else if id := metadata.UnreadConversationID; id != "" && id != value.unreadConversationID {
		value.unreadConversationID = id
		value.Unread, value.FirstUnreadSeq = 0, 0
	}
	if found {
		value.SessionMode = metadata.Mode
		value.SessionIntegration = metadata.Integration
		if !metadata.ActivityAt.IsZero() {
			value.LastActivityAt = &metadata.ActivityAt
		}
	} else if read.err == nil {
		// Standalone headless sandboxes can exist without a conversation.
		value.ServiceControlled = value.creationOrigin == session.CreationOriginAPI
		value.SessionMode = SessionModeSolo
		value.SessionIntegration = chatintegrations.IntegrationAPI
	}
	// The link lookup uses API for an unlinked conversation. Only the frozen
	// creation origin can confirm that an unlinked sandbox was created by API.
	if value.SessionIntegration == chatintegrations.IntegrationAPI && value.creationOrigin != session.CreationOriginAPI {
		value.SessionIntegration = chatintegrations.IntegrationNone
	}
	if read.err == nil {
		if metadata.Work != nil {
			working := metadata.Work.Working || metadata.Work.TurnRunning
			value.ConversationActivity = &ConversationActivity{Working: &working, Background: metadata.Work.BackgroundOnly, Uncertain: metadata.Work.Uncertain}
		}
		if observation := value.executionObservation; observation != nil {
			stopping := observation.State == "stopping" || observation.State == "termination_unconfirmed"
			if metadata.Work == nil || slices.ContainsFunc(metadata.Work.Executions[:], func(execution conversation.ExecutionWork) bool {
				return execution.ID != "" && execution.ID == observation.ExecutionID && (stopping || execution.Working)
			}) {
				value.ExecutionObservation = observation
			}
		}
	}
}

// refreshSessionSummariesLocked rereads the sidebar metadata of the changed
// sandboxes in one batch with one publication. One batch is in flight per
// owner. While a full load, the batch retry or another batch runs, every
// change is requeued: each may predate it, and an older answer could
// otherwise publish after a newer one.
func (m *Manager) refreshSessionSummariesLocked(ownerID string, owner *ownerProjection, changed map[string]struct{}) {
	source, ok := m.source.(SessionConversationSource)
	if !ok {
		return
	}
	if len(owner.clients) == 0 || owner.load != nil {
		// The load, the first subscription's or a later one, may have read
		// these sandboxes before they changed, and may bring some of them to
		// the list for the first time.
		for sessionID := range changed {
			m.requeueSessionSummaryLocked(owner, sessionID)
		}
		return
	}
	var ids []string
	for sessionID := range changed {
		if snapshotHasConversationSession(owner.snapshot, sessionID) {
			ids = append(ids, sessionID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if owner.sessionModeRead != nil || owner.summaryRead != nil {
		for _, sessionID := range ids {
			m.requeueSessionSummaryLocked(owner, sessionID)
		}
		return
	}
	slices.Sort(ids)
	m.startSessionSummaryLocked(ownerID, owner, source, ids)
}

func (m *Manager) requeueSessionSummaryLocked(owner *ownerProjection, sessionID string) {
	if owner.summaryChanges == nil {
		owner.summaryChanges = make(map[string]struct{})
	}
	owner.summaryChanges[sessionID] = struct{}{}
	if owner.flushAt.IsZero() {
		owner.flushAt = m.cfg.Now().Add(m.cfg.CoalesceEvery)
	}
}

// A full load started after this read reads at least as recent metadata and
// supersedes it, including when the batch finishes later.
func (m *Manager) startSessionSummaryLocked(ownerID string, owner *ownerProjection, source SessionConversationSource, ids []string) {
	operation := &sessionModeRead{ids: ids}
	owner.summaryRead = operation
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		read := m.readConversationBatch(m.ctx, source, ownerID, ids)
		// Retry this batch once. A list signal has already gone out and
		// there may be no further activity before the next full refresh.
		if read.err != nil {
			select {
			case <-m.ctx.Done():
			case <-time.After(m.cfg.CoalesceEvery):
				m.mu.Lock()
				retry := !operation.superseded && m.owners[ownerID] == owner && len(owner.clients) > 0
				m.mu.Unlock()
				if retry {
					read = m.readConversationBatch(m.ctx, source, ownerID, ids)
				}
			}
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if owner.summaryRead == operation {
			owner.summaryRead = nil
		}
		if operation.superseded || m.owners[ownerID] != owner || len(owner.clients) == 0 {
			return
		}
		next := cloneSnapshot(owner.snapshot)
		changed := false
		for i := range next.Sessions {
			if value := &next.Sessions[i]; slices.Contains(ids, value.ID) && hasConversationMetadata(*value) {
				applySessionConversation(value, read)
				changed = true
			}
		}
		if changed {
			m.publishLocked(ownerID, owner, next)
		}
	}()
}

func snapshotHasConversationSession(snapshot Snapshot, sessionID string) bool {
	for _, value := range snapshot.Sessions {
		if value.ID == sessionID {
			return hasConversationMetadata(value)
		}
	}
	return false
}

// Use the existing activity tick for a bounded metadata-only recovery. A full
// inventory load supersedes this read, including when it finishes first.
// While a scoped batch runs, the retry waits for a later tick: its batch
// could answer older than that one.
func (m *Manager) retrySessionModesLocked(ownerID string, owner *ownerProjection) {
	if owner.sessionModeRetries == 0 || owner.load != nil || owner.sessionModeRead != nil || owner.summaryRead != nil {
		return
	}
	source, ok := m.source.(SessionConversationSource)
	if !ok {
		return
	}
	var ids []string
	for _, value := range owner.snapshot.Sessions {
		if hasConversationMetadata(value) {
			ids = append(ids, value.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	operation := &sessionModeRead{}
	owner.sessionModeRead = operation
	owner.sessionModeRetries--
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		read := m.readConversationBatch(m.ctx, source, ownerID, ids)
		m.mu.Lock()
		defer m.mu.Unlock()
		owner.sessionModeRead = nil
		if read.err != nil || operation.superseded || m.owners[ownerID] != owner || len(owner.clients) == 0 {
			return
		}
		next := cloneSnapshot(owner.snapshot)
		next.sessionModesPending = false
		owner.sessionModeRetries = 0
		applySessionModes(&next, read)
		m.publishLocked(ownerID, owner, next)
	}()
}
