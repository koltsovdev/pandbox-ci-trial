package mattermost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const contentRefusalLimit = 4

const crossChannelRootError = "api.post.create_post.channel_root_id.app_error"

// Only an actual post RPC can supply this evidence. A failed marker read,
// pacing failure or lost authority cannot count toward replacing a write.
type postContentRefusal struct {
	error
	key    deliveryWriteKey
	status statusError
	appID  string
	target string // the edit target or the root of a create
	edit   bool
}

func (e postContentRefusal) Unwrap() error { return e.error }

func classifyPostRefusal(err error, key deliveryWriteKey, target string, edit bool) error {
	var status statusError
	if key.kind != "event" || !errors.As(err, &status) ||
		(status != http.StatusBadRequest && status != http.StatusRequestEntityTooLarge) {
		return err
	}
	var apiErr postAPIError
	if status == http.StatusBadRequest && (!errors.As(err, &apiErr) || apiErr.id == "" || apiErr.id == archivedChannelError) {
		return err
	}
	return postContentRefusal{error: err, key: key, status: status, appID: apiErr.id, target: target, edit: edit}
}

type contentRejection struct {
	key        deliveryWriteKey
	status     statusError
	appID      string
	target     string
	count      int
	edit       bool
	forgetRoot bool
}

func (w *replayWrites) countRefusal(refusal postContentRefusal) int {
	next := contentRejection{key: refusal.key, status: refusal.status, appID: refusal.appID, target: refusal.target, edit: refusal.edit}
	previous := w.rejection
	previous.count = 0
	if previous == next {
		next.count = w.rejection.count
	}
	next.count++
	w.rejection = next
	return next.count
}

func (s replaySink) SendEvent(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	event, pending := s.resolveSandboxDeletionEvent(ctx, current, event)
	if pending {
		return delivery.Result{Outcome: delivery.PendingOutcome}
	}
	ctx = context.WithValue(ctx, proofPageKey{}, &proofPage{})
	eventCtx := s.scoped(ctx, event.Seq, "event")
	noticeCtx := s.scoped(ctx, event.Seq, "content-refusal")
	s.writes.eventAt = event.At
	if event.Type == conversation.EventMessageDelivered {
		if _, posted := s.partnerPostForOutcome(event); !posted {
			return delivery.Result{Outcome: delivery.Skipped}
		}
	}
	visible, disabled, err := s.chatOutputVisibility(eventCtx, current, event)
	if err != nil {
		return delivery.Result{Outcome: delivery.Deferred, Err: err}
	}
	if !visible {
		return s.sendChatOutput(eventCtx, current, event, visible, disabled)
	}
	silentInput := event.Type == conversation.EventUserInput && event.WebInputText() == ""
	if s.writes.recovering && !s.writes.replacement && !s.writes.replacementChecked && !silentInput {
		scope := noticeCtx.Value(replayWriteContextKey{}).(replayWriteScope)
		receipt, key := scope.receipt("create/")
		found, err := receipt.readback(noticeCtx, s.worker.client, key, true, s.checkLink, nil)
		if err != nil {
			return delivery.Result{Outcome: delivery.Unconfirmed, Err: err}
		}
		s.writes.replacementChecked = true
		if found.ID != "" {
			s.settleSkippedThreadEvent(current, event)
			return delivery.Result{Outcome: delivery.Delivered}
		}
	}
	if !s.writes.replacement {
		result := s.sendChatOutput(eventCtx, current, event, visible, disabled)
		rejected, replace, err := s.contentReplacement(eventCtx, result)
		if err != nil {
			return delivery.Result{Outcome: delivery.Unconfirmed, Err: err, PartiallyDelivered: result.PartiallyDelivered}
		}
		if !replace {
			return result
		}
		s.writes.replacement = true
		s.writes.rejection = rejected
	}
	// The original receipt keeps its uncertain state. Only the separate,
	// deterministic notice may settle this event, so its failures never recurse.
	s.busy.Store(true)
	defer s.busy.Store(false)
	notice := post{Message: fmt.Sprintf("Pandbox could not confirm delivery of conversation event %d in full. Delivery continues.", event.Seq)}
	part := s.createPost(noticeCtx, notice, s.write, true)
	part.permanent = false
	result := outputResult(part)
	if result.Outcome == delivery.Delivered || result.Outcome == delivery.Skipped {
		s.settleSkippedThreadEvent(current, event)
		s.finishContentReplacement(event, s.writes.rejection)
	}
	return result
}

func (s replaySink) contentReplacement(ctx context.Context, result delivery.Result) (contentRejection, bool, error) {
	var mismatch toolRootMismatch
	if errors.As(result.Err, &mismatch) {
		return contentRejection{target: string(mismatch), forgetRoot: true}, true, nil
	}
	var refusal postContentRefusal
	if result.Permanent || !errors.As(result.Err, &refusal) {
		s.writes.rejection = contentRejection{}
		return contentRejection{}, false, nil
	}
	replace, err := s.canReplaceContent(ctx, refusal)
	forgetRoot := !refusal.edit && (refusal.appID == invalidRootError || refusal.appID == crossChannelRootError)
	return contentRejection{target: refusal.target, edit: refusal.edit, forgetRoot: forgetRoot}, replace, err
}

func (s replaySink) canReplaceContent(ctx context.Context, refusal postContentRefusal) (bool, error) {
	switch refusal.appID {
	case postEditTimeLimitError:
		return refusal.edit, nil
	case invalidRootError, crossChannelRootError:
		if refusal.edit || refusal.target == "" {
			return false, nil
		}
		if err := s.checkLink(ctx); err != nil {
			return false, err
		}
		_, err := s.worker.client.getPost(ctx, refusal.target)
		if hasPostError(err, http.StatusNotFound, missingPostError) {
			return true, nil
		}
		return false, err
	case "model.post.is_valid.message_length.app_error", "model.post.is_valid.props.app_error",
		"model.post.is_valid.hashtags.app_error", "model.post.is_valid.file_ids.app_error", "model.post.is_valid.filenames.app_error":
		// Count the same refusal even if its code is recognized. Size errors
		// that can be split still use the existing definite-refusal path.
	default:
		if strings.HasPrefix(refusal.appID, "model.post.is_valid.") {
			return false, nil
		}
	}
	return s.writes.countRefusal(refusal) >= contentRefusalLimit, nil
}

func (s replaySink) finishContentReplacement(event conversation.Event, rejected contentRejection) {
	if !rejected.edit {
		if rejected.forgetRoot {
			s.forgetAnchor(event.Role, rejected.target)
		}
		return
	}
	for key, tool := range s.toolPosts {
		if tool.ID == rejected.target {
			tool.clock.stop()
			delete(s.toolPosts, key)
		}
	}
	if plan := s.plans[event.Role]; plan.id == rejected.target {
		s.setPlan(event.Role, planPost{turn: plan.turn, closed: true})
	}
	if s.partnerPosts != nil {
		messageID := eventText(event, "message_id")
		if entry, ok := s.partnerPosts.posts.Load(messageID); ok && entry.(partnerPost).post.ID == rejected.target {
			s.partnerPosts.posts.Delete(messageID)
		}
	}
}
