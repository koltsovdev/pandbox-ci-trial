package telegram

import (
	"context"
	"strings"
	"sync"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const agentReplyHistory = 256

type agentPostKey struct {
	bot, chat, message int64
}

type agentPost struct {
	target linkedRoom
	role   conversation.Role
}

type agentReplyPosts struct {
	mu      sync.Mutex
	entries map[agentPostKey]agentPost
	order   [agentReplyHistory]agentPostKey
	next    int
}

func (p *agentReplyPosts) remember(key agentPostKey, post agentPost) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries == nil {
		p.entries = make(map[agentPostKey]agentPost, agentReplyHistory)
	}
	if _, exists := p.entries[key]; !exists {
		delete(p.entries, p.order[p.next])
		p.order[p.next] = key
		p.next = (p.next + 1) % len(p.order)
	}
	p.entries[key] = post
}

func (p *agentReplyPosts) role(key agentPostKey, target linkedRoom) conversation.Role {
	p.mu.Lock()
	defer p.mu.Unlock()
	if post := p.entries[key]; post.target == target {
		return post.role
	}
	return ""
}

func (s *outputSink) rememberAgentPost(id int64, role conversation.Role) {
	if id <= 0 || !role.Valid() || s.generation == "" {
		return
	}
	key := agentPostKey{bot: s.worker.config.BotID, chat: s.room.id, message: id}
	s.worker.posts.remember(key, agentPost{target: linkedRoom{s.link, s.generation}, role: role})
}

const (
	unverifiedReply     = "Pandbox could not verify which agent wrote that message. Send it again as a new message for the Primary agent."
	unverifiedPairReply = unverifiedReply + " Or use /peer <message> for Peer."
)

type inputRoute struct {
	role conversation.Role
	text string
}

func (w *worker) routeInput(ctx context.Context, r *room, input *roomInput, first message, rest []message) (inputRoute, error) {
	target := linkedRoom{input.link, input.generation}
	text := first.Text
	if first.hasFile() || first.MediaGroup != "" {
		text = albumCommandMessage(first, rest).Caption
	}
	var replyID int64
	for _, item := range append([]message{first}, rest...) {
		if item.ExternalReply != nil {
			w.sayUnverifiedReply(ctx, r, target, first)
			return inputRoute{}, nil
		}
		if item.ReplyTo == nil {
			continue
		}
		if item.ReplyTo.ID <= 0 || (replyID != 0 && replyID != item.ReplyTo.ID) {
			w.sayUnverifiedReply(ctx, r, target, first)
			return inputRoute{}, nil
		}
		replyID = item.ReplyTo.ID
	}
	if replyID != 0 {
		role := w.posts.role(agentPostKey{bot: w.config.BotID, chat: r.id, message: replyID}, target)
		if !role.Valid() {
			w.sayUnverifiedReply(ctx, r, target, first)
			return inputRoute{}, nil
		}
		if body, peer, ignored := peerInput(text, w.config.Username); peer || ignored {
			if ignored {
				return inputRoute{}, nil
			}
			if role != conversation.Peer || body == "" {
				w.replyToInput(ctx, r, first, *input, "Send /peer followed by a message as a new message to reach Peer.")
				return inputRoute{}, nil
			}
			return inputRoute{role: role, text: body}, nil
		}
		return inputRoute{role: role, text: text}, nil
	}
	body, peer, ignored := peerInput(text, w.config.Username)
	if ignored {
		return inputRoute{}, nil
	}
	if !peer {
		return inputRoute{role: conversation.Primary, text: text}, nil
	}
	if body == "" {
		w.replyToInput(ctx, r, first, *input, "Send /peer followed by a message.")
		return inputRoute{}, nil
	}
	current, err := w.service.deps.Conversations.Get(ctx, w.owner, input.link.ConversationID)
	if err != nil {
		return inputRoute{}, err
	}
	if current.ID != input.link.ConversationID {
		return inputRoute{}, delivery.ErrLinkChanged
	}
	if !current.Paired() || current.Participant(conversation.Peer) == nil {
		w.replyToInput(ctx, r, first, *input, "This is a solo room. Send your message without /peer to reach the Primary agent.")
		return inputRoute{}, nil
	}
	return inputRoute{role: conversation.Peer, text: body}, nil
}

func peerInput(text, username string) (body string, peer, ignored bool) {
	word, body := roomCommandBody(text)
	switch {
	case strings.EqualFold(word, "/peer"):
		return body, true, false
	default:
		command, account, found := strings.Cut(word, "@")
		if found && strings.EqualFold(command, "/peer") {
			if account == "" || !strings.EqualFold(account, strings.TrimPrefix(username, "@")) {
				return "", false, true
			}
			return body, true, false
		}
	}
	return "", false, false
}

func (w *worker) sayUnverifiedReply(ctx context.Context, r *room, target linkedRoom, first message) {
	text := unverifiedReply
	current, err := w.service.deps.Conversations.Get(ctx, w.owner, target.link.ConversationID)
	if err == nil && current.ID == target.link.ConversationID && current.Paired() {
		text = unverifiedPairReply
	}
	w.replyToInput(ctx, r, first, roomInput{link: target.link, generation: target.generation}, text)
}

func (w *worker) sayToLink(ctx context.Context, r *room, target linkedRoom, text string) {
	_ = w.send(ctx, r, sendMessage{ChatID: r.id, Text: text}, func(ctx context.Context) error {
		return w.authorize(ctx, target.link, target.generation)
	})
}
