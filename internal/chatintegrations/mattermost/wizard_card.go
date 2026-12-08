package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

const (
	wizardRefreshInterval = 5 * time.Second
	wizardReadTimeout     = 15 * time.Second
	wizardIdleTimeout     = 2 * time.Minute
)

// A view's key includes the values behind buttons as well as its rendered
// text. Equal labels can still select different profiles or configurations.
type wizardView struct {
	key            string
	values         any
	groups         []controlGroup
	refresh        func(context.Context) wizardView
	reloadProfiles func(context.Context) wizardView
}

type wizardCard struct {
	view              *wizardView
	controls          *interaction
	stopObserving     context.CancelFunc
	observationPaused bool
	lastEditPost      string
}

func (c *wizardCard) stopObserver() {
	if c.stopObserving != nil {
		c.stopObserving()
		c.stopObserving = nil
	}
}

func (r *room) clearWizard() {
	if r.wizard != nil {
		r.wizard.stopObserver()
		r.wizard = nil
	}
}

func (r *room) pauseWizardObservation() {
	if r.wizard != nil {
		r.wizard.observationPaused = true
		r.wizard.stopObserver()
	}
}

func makeWizardView(values any, groups ...controlGroup) wizardView {
	type displayGroup struct {
		Title, Text, Selected string
		Labels                []string
	}
	var display []displayGroup
	for _, group := range groups {
		g := displayGroup{Title: group.title, Text: group.text, Selected: group.selected}
		for _, item := range group.choices {
			g.Labels = append(g.Labels, item.label)
		}
		display = append(display, g)
	}
	key, err := json.Marshal(struct {
		Values any
		Groups []displayGroup
	}{values, display})
	if err != nil {
		// All production keys use known JSON types. A bad key must never
		// make two different sets of actions equivalent.
		return wizardView{values: values, groups: groups}
	}
	return wizardView{key: string(key), values: values, groups: groups}
}

// The room lock covers publication and both action and observer transitions.
func (w *worker) setWizardView(ctx context.Context, r *room, view wizardView, force bool) {
	card := r.wizard
	if card == nil {
		card = &wizardCard{}
		r.wizard = card
	}
	// Explicit interaction starts a fresh observation window.
	card.stopObserver()
	card.observationPaused = false
	if w.bindWizardView(r, card, view) || force || r.interaction == nil || r.interaction != card.controls {
		w.publishWizard(ctx, r, card)
	}
	w.updateWizardObserver(r, card)
}

func (w *worker) bindWizardView(r *room, card *wizardCard, view wizardView) bool {
	changed := card.view == nil || view.key == "" || card.view.key != view.key
	card.view = &view
	if changed {
		card.controls = nil
		r.interaction = nil
	} else if card.controls != nil {
		w.bindWizardControls(r, card)
	}
	return changed
}

// An explicit action can replace a wizard post that can no longer be edited.
func (w *worker) publishWizard(ctx context.Context, r *room, card *wizardCard) {
	if w.boundUser() == "" {
		return
	}
	for range 2 {
		if !w.ensureControlPost(ctx, r) || !w.patchWizard(ctx, r, card) {
			return
		}
	}
}

// The observer can only patch. A definite failure invalidates the signed
// controls and leaves the step for New. An ambiguous failure retains the
// exact payload for a retry against the same post.
func (w *worker) patchWizard(ctx context.Context, r *room, card *wizardCard) (needsReplacement bool) {
	owner := w.boundUser()
	if owner == "" || r.postID == "" {
		return false
	}
	if card.controls == nil {
		groups := slices.Clone(card.view.groups)
		for i := range groups {
			groups[i].pendingMessage = controlPostText
		}
		card.controls = w.controlInteraction(owner, r, groups)
		w.bindWizardControls(r, card)
	}
	card.lastEditPost = r.postID
	err := w.client.editPost(ctx, r.postID, controlPostText, card.controls.props)
	if err == nil {
		r.interaction = card.controls
		return false
	}
	r.interaction = nil
	if w.controlPostUnavailable(ctx, r.postID, err) {
		r.postID, card.controls = "", nil
		card.stopObserver()
		return true
	}
	if ctx.Err() == nil {
		w.service.deps.Logger.Warn("could not publish Mattermost wizard", "error", err)
	}
	return false
}

// A failed edit can leave old buttons visible even after the room has
// invalidated them. A signed click on that post can reload the profile view.
// On success the launched action takes ownership of the room lock.
func (w *worker) refreshAfterFailedWizardEdit(r *room, req ActionRequest) bool {
	card := r.wizard
	if r.interaction != nil || card == nil || card.lastEditPost != req.PostID || card.view.reloadProfiles == nil {
		return false
	}
	return w.launch(func() {
		defer r.mu.Unlock()
		ctx, cancel := context.WithTimeout(w.ctx, wizardReadTimeout)
		defer cancel()
		if w.authorized(req.UserID) && w.wizardStillUnlinked(ctx, r) {
			w.setWizardView(ctx, r, card.view.reloadProfiles(ctx), true)
		}
	})
}

// A fresh observation with the same display can supply newer catalog data
// for its actions, using the already published IDs and signatures.
func (w *worker) bindWizardControls(r *room, card *wizardCard) {
	attachments := card.controls.props["attachments"].([]attachment)
	for i, group := range card.view.groups {
		for j, item := range group.choices {
			id := attachments[i].Actions[j].ID
			card.controls.choices[id] = w.roomChoice(r, Link{}, item.label, item.run)
		}
	}
}

// Only observed views and known posts with a pending update need a ticker.
func (w *worker) updateWizardObserver(r *room, card *wizardCard) {
	if !wizardObservationNeeded(r, card) {
		card.stopObserver()
		return
	}
	if card.stopObserving != nil {
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, wizardIdleTimeout)
	if w.launch(func() { w.observeWizard(ctx, r, card) }) {
		card.stopObserving = cancel
	} else {
		cancel()
	}
}

func wizardObservationNeeded(r *room, card *wizardCard) bool {
	return !card.observationPaused && r.postID != "" &&
		(card.view.refresh != nil || r.interaction == nil || r.interaction != card.controls)
}

func (w *worker) observeWizard(ctx context.Context, r *room, card *wizardCard) {
	ticker := time.NewTicker(wizardRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !w.refreshWizard(ctx, r, card) {
				return
			}
		}
	}
}

func (w *worker) refreshWizard(parent context.Context, r *room, card *wizardCard) bool {
	if !r.mu.TryLock() {
		return true
	}
	if r.wizard != card || r.postID == "" || parent.Err() != nil {
		r.mu.Unlock()
		return false
	}
	view := card.view
	ctx, cancel := context.WithTimeout(parent, wizardReadTimeout)
	defer cancel()
	if r.interaction == nil || r.interaction != card.controls {
		if w.wizardStillUnlinked(ctx, r) {
			w.patchWizard(ctx, r, card)
		}
		needed := wizardObservationNeeded(r, card)
		if !needed {
			card.stopObserver()
		}
		r.mu.Unlock()
		return needed
	}
	r.mu.Unlock()
	if view.refresh == nil {
		return true
	}
	next := view.refresh(ctx)
	if ctx.Err() != nil || !r.mu.TryLock() {
		return true
	}
	defer r.mu.Unlock()
	// A click might have changed the view while the catalogs were read.
	if r.wizard == card && card.view == view {
		needsPatch := next.key == "" || next.key != view.key || r.interaction == nil || r.interaction != card.controls
		if needsPatch && !w.wizardStillUnlinked(ctx, r) {
			return true
		}
		w.bindWizardView(r, card, next)
		if needsPatch {
			w.patchWizard(ctx, r, card)
		}
		if !wizardObservationNeeded(r, card) {
			card.stopObserver()
			return false
		}
	}
	return true
}

func (w *worker) wizardStillUnlinked(ctx context.Context, r *room) bool {
	_, err := w.link(ctx, r)
	return errors.Is(err, ErrNoLink) && w.checkRoomAccess(ctx, r) == nil
}
