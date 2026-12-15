package mattermost

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"sync"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

const (
	threadRoleProp         = "pandbox_thread_role"
	threadConversationProp = "pandbox_thread_conversation"
	threadGenerationProp   = "pandbox_thread_generation"
	invalidRootError       = "api.post.create_post.root_id.app_error"
	missingPostError       = "app.post.get.app_error"
	threadRouteLimit       = 512
)

// The cache belongs to one reader and link generation. Unlike the current
// anchor, a confirmed thread can still receive input after a turn ends.
type threadRoutes struct {
	mu    sync.Mutex
	roots map[string]threadRoute
	order []string
	next  int
}

type threadRoute struct {
	role conversation.Role
	slot int
}

func (r *threadRoutes) role(id string) conversation.Role {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.roots[id].role
}

func (r *threadRoutes) remember(id string, role conversation.Role) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.roots[id]; exists {
		return
	}
	if r.roots == nil {
		r.roots = make(map[string]threadRoute)
		r.order = make([]string, threadRouteLimit)
	}
	delete(r.roots, r.order[r.next])
	r.roots[id] = threadRoute{role: role, slot: r.next}
	r.order[r.next] = id
	r.next = (r.next + 1) % len(r.order)
}

func (r *threadRoutes) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.roots[id]; ok {
		r.order[entry.slot] = ""
		delete(r.roots, id)
	}
}

func (s *eventSender) postTurn(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	role := event.Role
	switch eventText(event, "phase") {
	case "completed":
		root := ""
		if status := eventText(event, "status"); status == "completed" || status == "interrupted" {
			root = s.placement.Anchor(role)
		}
		// A confirmed notice can advance past a refused card. Either way,
		// the next tool must know this turn ended.
		s.placement.EndTurn(role)
		if eventText(event, "reason") == conversation.ReasonSandboxClosed {
			return nil
		}
		if event.Agent == "" {
			event.Agent = current.View(role).Spec.Kind
		}
		card := turnCard(event)
		return s.postInThread(ctx, current, event, root, false, func(root string) eventResult {
			return s.postCard(ctx, current, event, card, root)
		})
	}
	return nil
}

func (s *eventSender) rootProps(props map[string]any, roomID string, role conversation.Role) map[string]any {
	if s.generation == "" || roomID == "" || !role.Valid() {
		return props
	}
	props = maps.Clone(props)
	if props == nil {
		props = make(map[string]any, 3)
	}
	props[threadRoleProp] = string(role)
	props[threadConversationProp] = roomID
	props[threadGenerationProp] = s.generation
	return props
}

func (s *eventSender) rememberThread(id string, role conversation.Role) {
	if s.routes != nil && role.Valid() {
		s.routes.remember(id, role)
	}
}

func (w *worker) threadRole(ctx context.Context, reader *roomReader, link Link, rootID string) conversation.Role {
	if reader == nil || reader.Generation == "" || w.config.BotID == "" {
		return ""
	}
	if role := reader.Data.role(rootID); role.Valid() {
		return role
	}
	role := w.readThreadRole(ctx, link, reader.Generation, rootID)
	if role.Valid() {
		reader.Data.remember(rootID, role)
	}
	return role
}

func (w *worker) readThreadRole(ctx context.Context, link Link, generation, rootID string) conversation.Role {
	if generation == "" || w.config.BotID == "" {
		return ""
	}
	root, err := w.client.getPost(ctx, rootID)
	if err != nil || root.ID != rootID || root.RootID != "" || root.ChannelID != link.ChannelID ||
		root.UserID != w.config.BotID || root.Props[threadConversationProp] != link.ConversationID ||
		root.Props[threadGenerationProp] != generation {
		return ""
	}
	value, _ := root.Props[threadRoleProp].(string)
	role := conversation.Role(value)
	if !role.Valid() {
		return ""
	}
	return role
}

// Only the ordered sender touches anchors and the open turn identifiers.
func (s *eventSender) setAnchor(role conversation.Role, id string) {
	s.placement.SetAnchor(role, id)
	s.rememberThread(id, role)
}

func (s *eventSender) forgetAnchor(role conversation.Role, id string) {
	if s.placement.Anchor(role) == id {
		s.placement.ClearAnchor(role)
	}
	if s.routes != nil {
		s.routes.forget(id)
	}
}

func (s *eventSender) workingAnchor(ctx context.Context, current conversation.Conversation, event conversation.Event) partResult {
	identity := s.worker.answerIdentity(current, event)
	message := identity.prefix + "Working…"
	if identity.prefixWidth()+utf8.RuneCountInString("Working…") > s.postLimit {
		return partResult{outcome: deliveryRefused, permanent: true, err: errors.New("post limit is too small for the Mattermost working anchor")}
	}
	p := post{Message: message, Props: s.rootProps(identity.props, current.ID, event.Role), authorFallback: identity.fallback}
	result := s.createPost(replayPart(ctx, "working"), p, s.write, true)
	if result.outcome == deliveryConfirmed {
		s.setAnchor(event.Role, result.post.ID)
	}
	return result
}

// postInThread joins the optional Working post and its child into one event.
// Only a definite rejection at a previously confirmed, now-deleted root can
// be replaced. An ambiguous write or a visible prefix keeps its outcome.
func (s *eventSender) postInThread(ctx context.Context, current conversation.Conversation, event conversation.Event,
	root string, needAnchor bool, send func(string) eventResult) eventResult {
	scope, replaying := ctx.Value(replayWriteContextKey{}).(replayWriteScope)
	placement := replayThread{root: root}
	if replaying {
		if previous, ok := scope.writes.threadRoots[scope.key]; ok {
			placement = previous
			if previous.opened {
				// The prior sender may have created the Working root before
				// its checkpoint was confirmed.
				s.setAnchor(event.Role, previous.root)
			}
		}
	}
	sendAt := func(placement replayThread) eventResult {
		if replaying {
			scope.writes.threadRoots[scope.key] = placement
		}
		return send(placement.root)
	}
	if root := placement.root; root != "" {
		result := sendAt(placement)
		if len(result) != 1 || result[0].outcome != deliveryRefused ||
			!hasPostError(result[0].err, http.StatusBadRequest, invalidRootError) || !s.postMissing(ctx, root) {
			return result
		}
		s.forgetAnchor(event.Role, root)
		if replaying {
			delete(scope.writes.threadRoots, scope.key)
		}
		placement = replayThread{root: s.placement.Anchor(event.Role)}
	}
	if placement.root != "" || !needAnchor {
		return sendAt(placement)
	}
	anchor := s.workingAnchor(ctx, current, event)
	result := eventResult{anchor}
	if result.settled() {
		result = append(result, sendAt(replayThread{root: anchor.post.ID, opened: true})...)
	}
	return result
}

func (s *eventSender) postMissing(ctx context.Context, id string) bool {
	_, err := s.worker.client.getPost(ctx, id)
	return hasPostError(err, http.StatusNotFound, missingPostError)
}

func postEditMayHaveLostTarget(err error) bool {
	return errors.Is(err, statusError(http.StatusNotFound)) || errors.Is(err, statusError(http.StatusForbidden))
}

func hasPostError(err error, status statusError, id string) bool {
	var apiErr postAPIError
	return errors.As(err, &apiErr) && apiErr.status == status && apiErr.id == id
}
