package mattermost

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const postEditTimeLimitError = "api.post.update_post.permissions_time_limit.app_error"

// Confirmed roots awaiting delivery updates survive reader and worker
// replacement. A full process restart drops these bindings; thread props
// still recover the reply role, but cannot locate a root by message ID.
type partnerPostBindings struct {
	generation string
	posts      sync.Map // message ID -> partnerPost
}

func (s *Service) partnerBindings(link Link, generation string) *partnerPostBindings {
	next := &partnerPostBindings{generation: generation}
	for {
		value, loaded := s.partnerPosts.LoadOrStore(link, next)
		if !loaded {
			return next
		}
		current := value.(*partnerPostBindings)
		if current.generation == generation {
			return current
		}
		if s.partnerPosts.CompareAndSwap(link, current, next) {
			return next
		}
	}
}

type partnerPost struct {
	post      post
	address   string
	body      string
	recipient conversation.Role
}

func (s *eventSender) postPartnerMessage(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	from, to, ok := chatintegrations.PairMessageRoles(current, event)
	if !ok {
		return nil
	}
	identity := s.textAuthor(ctx, current, event)
	address := "**" + agentDisplayName(chatintegrations.AnswerAgentSpec(current, event)) + " → " + agentDisplayName(current.View(to).Spec) + "**"
	rootIdentity := identity
	rootIdentity.prefix = partnerPostHeader(address, "accepted by Pandbox")
	rootIdentity.fallback = "" // The addressed header already identifies the author.
	messageID := eventText(event, "message_id")
	thread := s.answerRoot(current, from, rootIdentity, func(p post) {
		if messageID != "" {
			if s.partnerPosts == nil {
				s.partnerPosts = &partnerPostBindings{}
			}
			s.partnerPosts.posts.Store(messageID, partnerPost{post: p, address: address,
				body: strings.TrimPrefix(p.Message, rootIdentity.prefix), recipient: to})
		}
	})
	// Keep room on the first post for the final delivery reason.
	thread.reserve = partnerReasonLimit
	return s.postAnswer(ctx, identity, eventText(event, "text"), thread)
}

func partnerPostHeader(address, status string) string {
	return address + " · _" + status + "_\n\n"
}

const partnerReasonLimit = 96

func (s *eventSender) partnerPostForOutcome(event conversation.Event) (partnerPost, bool) {
	if s.partnerPosts != nil {
		if value, ok := s.partnerPosts.posts.Load(eventText(event, "message_id")); ok {
			return value.(partnerPost), true
		}
	}
	return partnerPost{}, false
}

func (s *eventSender) updatePartnerDelivery(ctx context.Context, event conversation.Event, editOnly bool) eventResult {
	entry, ok := s.partnerPostForOutcome(event)
	if !ok {
		return nil
	}
	messageID := eventText(event, "message_id")
	var status string
	switch event.Type {
	case conversation.EventMessageDelivered:
		status = "delivered"
		if _, open := s.placement.OpenTurn(entry.recipient); !open {
			s.placement.ClearAnchor(entry.recipient)
		}
	case conversation.EventMessageDropped:
		status = "not delivered"
		if reason := deliveryReason(event); !editOnly && reason != "" {
			status += ": " + reason
		}
	case conversation.EventMessageUnknown:
		status = "delivery unknown"
	default:
		return nil
	}
	inline := cutCardText(status, s.postLimit-utf8.RuneCountInString(partnerPostHeader(entry.address, "")+entry.body))
	p := post{Message: partnerPostHeader(entry.address, inline) + entry.body, Props: entry.post.Props}
	if editOnly {
		s.partnerPosts.posts.Delete(messageID)
		return eventResult{s.editVisiblePostOnce(ctx, entry.post.ID, p)}
	}
	result := s.editReplayPost(ctx, entry.post.ID, p, func(ctx context.Context, update post) error {
		return s.worker.client.editPost(ctx, entry.post.ID, update.Message, update.Props)
	})
	if result.outcome == deliveryRefused {
		if hasPostError(result.err, http.StatusBadRequest, postEditTimeLimitError) {
			result = s.createPost(ctx, post{RootID: entry.post.ID, Message: cutCardText("Delivery status · "+status, s.postLimit)}, s.write, true)
		}
		if result.outcome == deliveryRefused && (postEditMayHaveLostTarget(result.err) ||
			hasPostError(result.err, http.StatusBadRequest, invalidRootError)) && s.postMissing(ctx, entry.post.ID) {
			s.partnerPosts.posts.Delete(messageID)
			return nil
		}
	}
	if result.outcome == deliveryConfirmed {
		s.partnerPosts.posts.Delete(messageID)
	}
	return eventResult{result}
}
