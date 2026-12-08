package terminal

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
)

type policyPreferences struct {
	enabled   bool
	revision  int64
	remembers int
}

func (p *policyPreferences) DeleteOnLastTab(context.Context, string) (bool, error) {
	return p.enabled, nil
}
func (p *policyPreferences) ClosePreferenceRevision(context.Context, string) (int64, error) {
	return p.revision, nil
}
func (p *policyPreferences) RememberClose(_ context.Context, _ string, revision int64) error {
	if revision == p.revision {
		p.enabled = true
		p.revision++
		p.remembers++
	}
	return nil
}

type policyRepository struct {
	Repository
	mu         sync.Mutex
	operations map[string]CloseOperation
	// failSaves fails that many saves (nothing stored); lostSaves stores
	// that many and reports an error; saved records every stored state.
	failSaves, lostSaves int
	saved                []CloseState
}

func (r *policyRepository) LoadTabClose(_ context.Context, id string) (CloseOperation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	op, ok := r.operations[id]
	if !ok {
		return op, ErrNotFound
	}
	return op, nil
}
func (r *policyRepository) SaveTabClose(_ context.Context, op CloseOperation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failSaves > 0 {
		r.failSaves--
		return errors.New("write timeout")
	}
	r.operations[op.ID] = op
	r.saved = append(r.saved, op.State)
	if r.lostSaves > 0 {
		r.lostSaves--
		return errors.New("acknowledgement lost")
	}
	return nil
}

func (r *policyRepository) savedStates() []CloseState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]CloseState(nil), r.saved...)
}

func policyFixture(t *testing.T) (*Service, *terminalRepository, *policyPreferences, *policyRepository) {
	t.Helper()
	preferences := &policyPreferences{}
	service, records, _ := newTerminalService(t, WithClosePolicy(preferences), WithCloseConversations(&closeConversations{}))
	t.Cleanup(service.Shutdown)
	record, _ := service.sessions.Get(t.Context(), "owner", "session")
	sessions, err := session.NewService(&terminalSessionRepository{record: record}, policySandboxRuntime{SandboxRuntime: service.runtime.(*terminalAgentRuntime)}, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	service.sessions = sessions
	repository := &policyRepository{Repository: records, operations: map[string]CloseOperation{}}
	service.repository = repository
	return service, records, preferences, repository
}

// closeConversations stores the open conversations by session for a close
// test. A stop reports the end only after end is called. failLookups and failStops fail that many calls; log
// records the calls.
type closeConversations struct {
	mu                     sync.Mutex
	open                   map[string][]*closeConversation
	failLookups, failStops int
	log                    []string
}

type closeConversation struct {
	id, owner string
	ended     bool
}

func (c *closeConversations) add(owner, sessionID, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = map[string][]*closeConversation{}
	}
	c.open[sessionID] = append(c.open[sessionID], &closeConversation{id: id, owner: owner})
}

// end confirms the conversation's end (its terminal status saved).
func (c *closeConversations) end(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, list := range c.open {
		for _, conversation := range list {
			if conversation.id == id {
				conversation.ended = true
			}
		}
	}
}

func (c *closeConversations) OpenConversationID(_ context.Context, owner, sessionID string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, "lookup")
	if c.failLookups > 0 {
		c.failLookups--
		return "", errors.New("lookup timeout")
	}
	for _, conversation := range c.open[sessionID] {
		if conversation.owner == owner && !conversation.ended {
			return conversation.id, nil
		}
	}
	return "", nil
}

func (c *closeConversations) StopConversation(_ context.Context, owner, id string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, "stop "+id)
	if c.failStops > 0 {
		c.failStops--
		return false, errors.New("stop unconfirmed")
	}
	for _, list := range c.open {
		for _, conversation := range list {
			if conversation.id == id && conversation.owner == owner {
				return conversation.ended, nil
			}
		}
	}
	return false, ErrNotFound
}

func (c *closeConversations) calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.log...)
}

func (r *policyRepository) PendingTabCloses(_ context.Context, filter CloseFilter) ([]CloseOperation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var pending []CloseOperation
	for _, op := range r.operations {
		if (op.State.Pending() || filter.Fencing && op.State.fencesConversations()) && (filter.OwnerID == "" || op.OwnerID == filter.OwnerID) && (filter.SessionID == "" || op.SessionID == filter.SessionID) {
			pending = append(pending, op)
		}
	}
	return pending, nil
}
