package mattermost

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const (
	channelInputPage              = 200
	inboundRetryAttempts          = 3
	inputSettlementBudget         = 5 * time.Second
	inputPreparationTimeoutNotice = "Pandbox ran out of time preparing this post. It was not sent to the agent. Resend it, or upload the files in Pandbox and send your message there."
)

var errInputPage = errors.New("could not verify a complete Mattermost input page")
var errInputPositionMoved = errors.New("the Mattermost input position changed")

type inputCatchupFailure struct {
	generation, operation, reason string
	status                        int
}

func (w *worker) newestInputPosition(ctx context.Context, channel string) (InputPosition, error) {
	list, err := w.client.channelPosts(ctx, channel, "", 1)
	if err != nil {
		return InputPosition{}, err
	}
	for _, id := range list.Order {
		p := list.Posts[id]
		if p.ID == id && p.CreateAt > 0 && p.ChannelID == channel {
			return InputPosition{CreateAt: p.CreateAt, PostID: p.ID, After: p.ID}, nil
		}
	}
	return InputPosition{}, errInputPage
}

func (w *worker) readChannelInput(r *room, event post, store InputPositions) {
	author := w.boundUser()
	ctx, cancel := context.WithTimeout(w.ctx, inboundTimeout)
	defer cancel()
	link, err := w.link(ctx, r)
	if errors.Is(err, ErrNoLink) {
		command := commandWord(event)
		if event.ID != "" && event.RootID == "" && (command == "new" || w.service.deps.Connections != nil && (command == "connect" || command == "disconnect")) {
			r.mu.Lock()
			defer r.mu.Unlock()
			// An earlier action can hold the lock beyond the lookup
			// deadline. An empty chat has no cursor to retry this command.
			routeCtx, finish := context.WithTimeout(w.ctx, inboundTimeout)
			defer finish()
			w.routePost(routeCtx, r, event, &commandTarget{post: event})
		}
		return
	}
	generation, generationErr := w.roomGeneration(ctx, r, link)
	if err != nil || generationErr != nil {
		return // discovery or the next wake retries from the stored boundary
	}
	target := commandTarget{post: post{ChannelID: r.id, UserID: author}, link: link, generation: generation}
	err = retryInbound(ctx, func() error { return w.catchUpChannelInput(ctx, r, store, target) })
	if err == nil {
		r.inputFailure = inputCatchupFailure{}
	} else if w.ctx.Err() == nil && !errors.Is(err, errRoomAccessDenied) && !errors.Is(err, delivery.ErrLinkChanged) {
		operation, reason, status := providerFailure(err)
		if operation == "" {
			operation = "catch_up_input"
		}
		failure := inputCatchupFailure{generation, operation, reason, status}
		if failure != r.inputFailure {
			r.inputFailure = failure
			w.service.deps.Logger.Warn("Mattermost input catch-up is waiting",
				"channel", r.id, "operation", operation, "reason_code", reason, "http_status", status)
		}
	}
}

func retryInbound(ctx context.Context, run func() error) error {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := run()
		var rate delivery.RateLimited
		rateLimited := errors.As(err, &rate)
		if attempt == inboundRetryAttempts ||
			(!postMayHaveSucceeded(err) && !rateLimited && !errors.Is(err, errInputPage)) {
			return err
		}
		if !wait(ctx, max(time.Duration(attempt)*time.Second, rate.RetryAfter)) {
			return ctx.Err()
		}
	}
}

func (w *worker) catchUpChannelInput(ctx context.Context, r *room, store InputPositions, target commandTarget) error {
	if err := w.checkCommandTarget(ctx, r, target); err != nil {
		return err
	}
	position, err := store.MattermostInputPosition(ctx, target.link, target.generation)
	if err != nil {
		return err
	}
	if position == nil {
		// The old record has no boundary. Like Legacy, start at the current
		// newest post and do not import previous use of the channel.
		newest, err := w.newestInputPosition(ctx, r.id)
		if err != nil {
			return err
		}
		return saveInputPosition(ctx, store, target, nil, newest)
	}

	anchor := position.anchor()
	for {
		posts, full, err := w.channelInputPage(ctx, r.id, anchor)
		if err != nil {
			return err
		}
		for _, source := range posts {
			if position.passed(source) {
				continue
			}
			next := position.advance(source)
			if err := w.settleChannelPost(ctx, r, store, target, position, next, source); err != nil {
				return err
			}
			*position = next
		}
		if !full {
			return nil
		}
		if len(posts) == 0 || posts[len(posts)-1].ID == anchor {
			return errInputPage
		}
		anchor = posts[len(posts)-1].ID
	}
}

// Mattermost's after parameter compares create_at strictly. Read again from
// the last timestamp before a tie, and hold back the last group on a full page.
func (w *worker) channelInputPage(ctx context.Context, channel, anchor string) ([]post, bool, error) {
	list, err := w.client.channelPosts(ctx, channel, anchor, channelInputPage)
	if err != nil {
		return nil, false, err
	}
	full := len(list.Order) >= channelInputPage
	posts := make([]post, 0, len(list.Order))
	for _, id := range list.Order {
		p := list.Posts[id]
		if p.ID != id || p.CreateAt <= 0 || p.ChannelID != channel {
			return nil, false, errInputPage
		}
		posts = append(posts, p)
	}
	slices.SortFunc(posts, func(a, b post) int {
		if a.CreateAt < b.CreateAt {
			return -1
		}
		if a.CreateAt > b.CreateAt {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	if full && len(posts) > 0 {
		last := posts[len(posts)-1].CreateAt
		for len(posts) > 0 && posts[len(posts)-1].CreateAt == last {
			posts = posts[:len(posts)-1]
		}
	}
	return posts, full, nil
}

func (w *worker) settleChannelPost(ctx context.Context, r *room, store InputPositions, target commandTarget,
	previous *InputPosition, next InputPosition, source post) error {
	if !w.authorized(target.post.UserID) {
		return errRoomAccessDenied
	}
	if source.UserID != target.post.UserID || !ordinaryPost(source) {
		return saveInputPosition(ctx, store, target, previous, next)
	}
	p, err := w.currentPost(ctx, source)
	if err != nil {
		return err
	}
	if p.ID == "" {
		return saveInputPosition(ctx, store, target, previous, next)
	}
	target.post = p
	if err := w.checkCommandTarget(ctx, r, target); err != nil {
		return err
	}
	command := commandWord(p)
	if command == "disconnect" && p.RootID == "" && w.service.deps.Connections != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := saveInputPosition(ctx, store, target, previous, next); err != nil {
			return err
		}
		return w.disconnectChat(ctx, r, target)
	}
	if command == "recap" && p.RootID == "" {
		// Settle the non-idempotent command before applying it. A restart
		// may lose an interrupted toggle, but will not toggle it back.
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := saveInputPosition(ctx, store, target, previous, next); err != nil {
			return err
		}
		w.toggleRecap(ctx, r, target.link, target.generation, p.UserID)
		return nil
	}
	var preparation inputPreparationError
	if priorityCommand(p, command) {
		for {
			done, joined := w.startPriorityCommand(r, p, command, &target)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
			}
			if !joined {
				break
			}
			// A live task may have ended before admission, for example on
			// a transient post read. Admitted tasks retain their post key.
		}
	} else {
		r.mu.Lock()
		link, send, err := w.routePost(ctx, r, p, &target)
		r.mu.Unlock()
		if err != nil {
			return err
		}
		if send {
			if link != target.link {
				return delivery.ErrLinkChanged
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			// One admitted attachment post gets its own bounded preparation
			// time. Earlier backlog work cannot turn it into a refusal.
			postCtx := ctx
			if len(p.FileIDs) != 0 {
				var cancel context.CancelFunc
				postCtx, cancel = context.WithTimeout(w.ctx, inboundTimeout)
				defer cancel()
			}
			if err := w.deliverRoomPost(postCtx, r, target, p); err != nil && !errors.As(err, &preparation) {
				return err
			}
		}
	}
	// A slow send or command must not give its expired preparation budget
	// to the position CAS.
	saveCtx, stopSave := context.WithTimeout(w.ctx, inputSettlementBudget)
	defer stopSave()
	if err := saveInputPosition(saveCtx, store, target, previous, next); err != nil {
		return err
	}
	// Commit the decision to skip the input before telling the owner to
	// resend it. Otherwise a later catch-up could deliver the same input.
	if preparation.error != nil {
		w.notifyInputPreparationFailure(r, target, preparation)
	}
	return nil
}

func (w *worker) notifyInputPreparationFailure(r *room, target commandTarget, failure inputPreparationError) {
	ctx, cancel := context.WithTimeout(w.ctx, inputSettlementBudget)
	defer cancel()
	if err := w.checkCommandTarget(ctx, r, target); err != nil {
		return
	}
	text := attachmentNotice(failure)
	if errors.Is(failure, context.DeadlineExceeded) {
		text = inputPreparationTimeoutNotice
	}
	w.say(ctx, r.id, text)
}

func saveInputPosition(ctx context.Context, store InputPositions, target commandTarget, previous *InputPosition, next InputPosition) error {
	saved, err := store.AdvanceMattermostInputPosition(ctx, target.link, target.generation, previous, next)
	if err == nil && !saved {
		err = errInputPositionMoved
	}
	return err
}
