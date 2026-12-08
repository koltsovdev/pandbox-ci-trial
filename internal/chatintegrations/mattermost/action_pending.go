package mattermost

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"
)

const (
	pendingActionProp    = "pandbox_pending_action"
	pendingActionFailure = "Pandbox could not complete this action. Send the command again to retry."
	actionLoadingText    = "Loading…"
)

func (i *interaction) pendingActionUpdate(actionID string) *actionUpdate {
	message := i.pendingMessage
	if message == "" {
		message = controlPostText
	}
	groups := slices.Clone(i.props["attachments"].([]attachment))
	for j := range groups {
		group := &groups[j]
		group.Actions = slices.Clone(group.Actions)
		clicked := slices.IndexFunc(group.Actions, func(b button) bool { return b.ID == actionID })
		if clicked >= 0 && message == controlPostText {
			group.Text += "\n\n" + actionLoadingText
		}
		for k := range group.Actions {
			button := &group.Actions[k]
			button.Disabled = true
			if clicked >= 0 {
				button.Style = ""
				if k == clicked {
					button.Style = "primary"
				}
			}
		}
	}
	return &actionUpdate{Message: message, Props: map[string]any{
		"attachments": groups, pendingActionProp: actionID,
	}}
}

// The callback response and the REST edits use different connections.
// Read back this click's version before issuing any edit to the same post.
func (w *worker) awaitPendingAction(req ActionRequest) bool {
	ctx, cancel := context.WithTimeout(w.ctx, restRequestTimeout)
	defer cancel()
	for delay := 50 * time.Millisecond; ctx.Err() == nil; delay = min(2*delay, 500*time.Millisecond) {
		p, err := w.client.getPost(ctx, req.PostID)
		if err == nil && p.Props[pendingActionProp] == req.Context.Action {
			return true
		}
		if errors.Is(err, statusError(http.StatusNotFound)) {
			return false
		}
		wait := delay
		var limited rateLimitError
		if errors.As(err, &limited) {
			wait = max(wait, limited.wait)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
	return false
}

func (w *worker) runPendingAction(r *room, req ActionRequest, selected choice) {
	var originalView *wizardView
	if r.wizard != nil {
		originalView = r.wizard.view
	}
	if !w.awaitPendingAction(req) {
		// A lost callback or deleted post still permits the action. Publish to
		// a fresh post so a late callback cannot obscure the new controls.
		r.postID = ""
	}
	ctx, cancel := context.WithTimeout(w.ctx, 90*time.Second)
	if w.authorized(req.UserID) {
		selected.run(ctx, req.Context.Action)
	}
	cancel()
	w.settlePendingAction(r, req, originalView)
}

func (w *worker) settlePendingAction(r *room, req ActionRequest, originalView *wizardView) {
	if r.postID == req.PostID && r.interaction != nil {
		return
	}
	// The operation can use up its deadline or return after a separate error
	// notice. Give the card its own opportunity to publish a usable result.
	ctx, cancel := context.WithTimeout(w.ctx, restRequestTimeout)
	defer cancel()
	if r.postID == req.PostID && r.wizard != nil && r.wizard.view != originalView {
		w.publishWizard(ctx, r, r.wizard)
		w.updateWizardObserver(r, r.wizard)
		return
	}
	// A create or Messenger switch may clear control state after editing the
	// post. Only replace a card that still shows this click's pending version.
	p, err := w.client.getPost(ctx, req.PostID)
	if err != nil || p.Props[pendingActionProp] != req.Context.Action {
		return
	}
	notice := pendingActionFailure
	if r.interaction != nil {
		notice = "Pandbox updated the controls in a new message."
	}
	props := w.controlInteraction("", r, []controlGroup{{text: notice}}).props
	if err := w.client.editPost(ctx, req.PostID, controlPostText, props); err != nil && !w.controlPostUnavailable(ctx, req.PostID, err) && ctx.Err() == nil {
		w.service.deps.Logger.Warn("could not clear the pending Mattermost action", "error", err)
	}
}
