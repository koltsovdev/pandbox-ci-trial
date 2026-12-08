package conversation

import (
	"container/list"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// A subagent link is the durable proof that a native child (a Codex thread,
// a Claude task) belongs to a participant. The CLI names a child's parent
// only once (a spawnAgent's receivers, a task_started of an agent task);
// later rows of the child name only the child. Links are never forgotten:
// a late row of an old child still belongs to its participant. They are
// small records beside the conversation's history, not part of it: event
// retention and a stop leave them.
//
// A link enters the state (PendingLinks) with the cursor that covers the row
// proving it, is stored by an idempotent insert after that save, and leaves
// the state with a later save once the store confirmed it. A lookup reads
// the pending links, then a bounded cache of stored links, then the store by
// the link's key; the store is never read whole.

// SubagentLink is one stored link.
type SubagentLink struct {
	// ID is the link's key (linkKey): the scope in which the provider's
	// child ID is unique, and the ID.
	ID             string `bson:"_id" json:"-"`
	Kind           string `bson:"kind" json:"-"` // always linkKind
	ConversationID string `bson:"conversation_id" json:"-"`
	Role           Role   `bson:"role" json:"-"`
	Provider       string `bson:"provider" json:"-"`
	// Session is the Claude session a task belongs to (a task ID is unique
	// only within it); empty for a Codex thread, unique in the
	// participant's Codex home.
	Session string `bson:"session,omitempty" json:"-"`
	ChildID string `bson:"child_id" json:"-"`
	// ParentThreadID: the Codex thread whose spawnAgent created the child;
	// ToolUseID: the Claude tool use that started the task. Empty when the
	// child is proven to belong to the participant but its parent is not
	// (a resumeAgent of a thread V1 had not seen).
	ParentThreadID string `bson:"parent_thread_id,omitempty" json:"-"`
	ToolUseID      string `bson:"tool_use_id,omitempty" json:"-"`
	// Via, Generation, FirstSeq and CreatedAt are first-seen facts: how,
	// in which process generation, after which event and when the link was
	// first observed. A later observation of the same link does not
	// change them.
	Via        string    `bson:"via" json:"-"`
	Generation int       `bson:"generation" json:"-"`
	FirstSeq   uint64    `bson:"first_seq" json:"-"`
	CreatedAt  time.Time `bson:"created_at" json:"-"`
}

// linkKind marks a link among the conversation's retention records.
const linkKind = "link"

// Ways a link is observed.
const (
	linkSpawn       = "spawn"
	linkResume      = "resume"
	linkTaskStarted = "task_started"
)

// LinkRepository stores subagent links.
type LinkRepository interface {
	// InsertSubagentLink stores link unless a link with its ID is stored,
	// and returns the stored one (link itself or the earlier one). Repeating
	// it is safe.
	InsertSubagentLink(context.Context, SubagentLink) (SubagentLink, error)
	// SubagentLinkByID reads one link; found is false when none is stored.
	SubagentLinkByID(ctx context.Context, id string) (link SubagentLink, found bool, err error)
}

// linkKey is the key of a child's link: the conversation, the participant,
// the provider and the native scope of the child's ID.
func linkKey(conversationID string, role Role, provider, session, child string) string {
	if provider == agents.Claude {
		return strings.Join([]string{linkKind, conversationID, string(role), provider, session, child}, "|")
	}
	return strings.Join([]string{linkKind, conversationID, string(role), provider, child}, "|")
}

// sameLink reports whether stored proves what link does: the same child of
// the same participant, and no other parent. A link observed again in a
// later generation, after another event or another way is the same link;
// a parent is never changed by a later observation.
func sameLink(stored, link SubagentLink) bool {
	return stored.ID == link.ID && stored.ConversationID == link.ConversationID && stored.Role == link.Role &&
		stored.Provider == link.Provider && stored.Session == link.Session && stored.ChildID == link.ChildID &&
		(link.ParentThreadID == "" || stored.ParentThreadID == "" || stored.ParentThreadID == link.ParentThreadID) &&
		(link.ToolUseID == "" || stored.ToolUseID == "" || stored.ToolUseID == link.ToolUseID)
}

// linkCacheSize bounds the stored links a Manager keeps in memory: only
// found links, so a miss is a lookup by key, never a lost row.
const linkCacheSize = 8192

// linkCache is a bounded LRU of stored links shared by the runners.
type linkCache struct {
	mu    sync.Mutex
	order *list.List // of SubagentLink, most recent first
	byID  map[string]*list.Element
	limit int
}

func newLinkCache(limit int) *linkCache {
	return &linkCache{order: list.New(), byID: map[string]*list.Element{}, limit: limit}
}

func (c *linkCache) get(id string) (SubagentLink, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.byID[id]
	if !ok {
		return SubagentLink{}, false
	}
	c.order.MoveToFront(element)
	return element.Value.(SubagentLink), true
}

func (c *linkCache) put(link SubagentLink) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.byID[link.ID]; ok {
		element.Value = link
		c.order.MoveToFront(element)
		return
	}
	c.byID[link.ID] = c.order.PushFront(link)
	for c.order.Len() > c.limit {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.byID, oldest.Value.(SubagentLink).ID)
	}
}

// errLinkLookup: a link could not be read; the row that needs it is not
// applied yet (a store failure does not make a child foreign).
var errLinkLookup = errors.New("subagent link could not be read")

// link finds the link of key: a pending one of the state, a cached one, or
// the stored one. found is false only when the store answered that none
// exists.
func (r *runner) link(role Role, key string) (link SubagentLink, found bool, err error) {
	a := r.conv.Participant(role)
	if index := slices.IndexFunc(a.PendingLinks, func(l SubagentLink) bool { return l.ID == key }); index >= 0 {
		return a.PendingLinks[index], true, nil
	}
	if link, ok := r.service.links.get(key); ok {
		return link, true, nil
	}
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	link, found, err = r.service.repository.SubagentLinkByID(ctx, key)
	if err != nil {
		r.service.logger.Warn("subagent link could not be read; the row waits", "conversation_id", r.conv.ID, "role", role, "error", err)
		return SubagentLink{}, false, errors.Join(errLinkLookup, err)
	}
	if found {
		r.service.links.put(link)
	}
	return link, found, nil
}

// observeLink adds a link the row proves to the state's pending links,
// unless it is pending already. A cached link is the same link stored: it
// needs no insert (sameLink), a different parent is a conflict that the
// insert resolves.
func (r *runner) observeLink(role Role, link SubagentLink) {
	a := r.conv.Participant(role)
	link.Kind, link.ConversationID, link.Role, link.Provider = linkKind, r.conv.ID, role, a.Spec.Kind
	link.ID = linkKey(r.conv.ID, role, a.Spec.Kind, link.Session, link.ChildID)
	link.Generation, link.FirstSeq, link.CreatedAt = a.Generation, r.conv.EventSeq, r.now()
	if slices.ContainsFunc(a.PendingLinks, func(l SubagentLink) bool { return l.ID == link.ID }) {
		return
	}
	if cached, ok := r.service.links.get(link.ID); ok && sameLink(cached, link) {
		return
	}
	a.PendingLinks = append(slices.Clone(a.PendingLinks), link)
	r.dirty = true
}

// storeLinks inserts the pending links a save confirmed, and drops from
// the state those the store confirmed, also after a lost answer (the
// insert is repeated by key). The first stored link wins: a pending one
// with another parent is logged and dropped, and the stored link is what
// the child's rows belong to. It reports whether the state changed (the
// next save writes it).
func (r *runner) storeLinks() bool {
	changed := false
	for _, role := range r.conv.Roles() {
		a := r.conv.Participant(role)
		if len(a.PendingLinks) == 0 {
			continue
		}
		var left []SubagentLink
		resolved := false
		for _, link := range a.PendingLinks {
			ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
			stored, err := r.service.repository.InsertSubagentLink(ctx, link)
			cancel()
			if err != nil {
				r.service.logger.Warn("subagent link was not stored; retrying", "conversation_id", r.conv.ID, "role", role, "error", err)
				left = append(left, link)
				continue
			}
			r.service.links.put(stored)
			if !sameLink(stored, link) {
				r.service.logger.Error("subagent link conflicts with the stored one; the stored one is kept", "conversation_id", r.conv.ID, "role", role,
					"child_id", link.ChildID, "stored_parent", stored.ParentThreadID+stored.ToolUseID, "observed_parent", link.ParentThreadID+link.ToolUseID)
			}
			resolved = true
		}
		if resolved {
			changed = true
			a.PendingLinks = left
			r.dirty = true
		}
	}
	return changed
}

// linksPending reports whether a participant has links to store.
func (r *runner) linksPending() bool {
	return slices.ContainsFunc(r.conv.Roles(), func(role Role) bool { return len(r.conv.Participant(role).PendingLinks) > 0 })
}
