package mattermost

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"time"
)

type ActionRequest struct {
	UserID    string        `json:"user_id"`
	ChannelID string        `json:"channel_id"`
	PostID    string        `json:"post_id"`
	Context   actionContext `json:"context"`
}

type actionContext struct {
	Action    string `json:"action"`
	Signature string `json:"signature"`
}

type ActionResponse struct {
	EphemeralText string        `json:"ephemeral_text,omitempty"`
	Update        *actionUpdate `json:"update,omitempty"`
}

type actionUpdate struct {
	Message string         `json:"message"`
	Props   map[string]any `json:"props"`
}

type choice struct {
	label string
	run   func(context.Context, string)
}

type interaction struct {
	choices        map[string]choice
	expires        time.Time
	props          map[string]any
	pendingMessage string
}

func (i *interaction) active() bool {
	return i != nil && (i.expires.IsZero() || time.Now().Before(i.expires))
}

func (w *worker) signature(userID, channelID, postID, actionID string) string {
	mac := hmac.New(sha256.New, w.signKey[:])
	mac.Write([]byte(userID + "\x00" + channelID + "\x00" + postID + "\x00" + actionID))
	return hex.EncodeToString(mac.Sum(nil))
}

var ErrActionForbidden = errors.New("action is not authorized")
var ErrActionInput = errors.New("action is incomplete")

func (s *Service) Action(req ActionRequest) (ActionResponse, error) {
	if req.UserID == "" || req.ChannelID == "" || req.PostID == "" || req.Context.Action == "" || req.Context.Signature == "" {
		return ActionResponse{}, ErrActionInput
	}
	s.mu.Lock()
	w := s.worker
	s.mu.Unlock()
	if w == nil || !w.authorized(req.UserID) {
		return ActionResponse{}, ErrActionForbidden
	}
	stale := ActionResponse{EphemeralText: "This button has expired. Send the command again to reopen it."}
	expected := w.signature(req.UserID, req.ChannelID, req.PostID, req.Context.Action)
	if !hmac.Equal([]byte(req.Context.Signature), []byte(expected)) {
		return stale, nil
	}
	value, found := w.chans.Load(req.ChannelID)
	if !found {
		return stale, nil
	}
	r := value.(*room)
	if !r.mu.TryLock() {
		return ActionResponse{EphemeralText: "Pandbox is processing an action in this channel. Please try again."}, nil
	}
	if r.wizard != nil && r.postID == "" {
		stale.EphemeralText = "This button has expired. Send `new` to reopen the wizard in this channel."
	}
	if r.postID != req.PostID || !r.interaction.active() {
		if w.refreshAfterFailedWizardEdit(r, req) {
			return ActionResponse{EphemeralText: "Pandbox is refreshing this wizard. Use the updated buttons when they appear."}, nil
		}
		r.mu.Unlock()
		return stale, nil
	}
	selected, exists := r.interaction.choices[req.Context.Action]
	if !exists {
		r.mu.Unlock()
		return stale, nil
	}
	var response ActionResponse
	card := r.wizard
	wizardAction := card != nil && r.interaction == card.controls
	if wizardAction || r.interaction.pendingMessage != "" {
		response.Update = r.interaction.pendingActionUpdate(req.Context.Action)
	}
	if wizardAction {
		card.controls = nil // a re-render of the same step needs fresh signed IDs
	}
	r.interaction = nil
	// Stock Mattermost bounds callback time. Accept the verified click
	// once, then perform the action and update the card under the room lock.
	if !w.launch(func() {
		defer r.mu.Unlock()
		if response.Update != nil {
			w.runPendingAction(r, req, selected)
			return
		}
		ctx, cancel := context.WithTimeout(w.ctx, 90*time.Second)
		defer cancel()
		if w.authorized(req.UserID) {
			selected.run(ctx, req.Context.Action)
		}
	}) {
		r.mu.Unlock()
		return stale, nil
	}
	return response, nil
}

type button struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Type        string         `json:"type"`
	Style       string         `json:"style,omitempty"`
	Disabled    bool           `json:"disabled,omitempty"`
	Options     []buttonOption `json:"options,omitempty"`
	Integration integration    `json:"integration"`
}

type buttonOption struct {
	Text  string `json:"text"`
	Value string `json:"value"`
}

type integration struct {
	URL     string        `json:"url"`
	Context actionContext `json:"context"`
}

type attachment struct {
	Title   string   `json:"title,omitempty"`
	Text    string   `json:"text"`
	Actions []button `json:"actions"`
}

type controlGroup struct {
	title          string
	text           string
	choices        []choice
	selected       string
	pendingMessage string
}

func (w *worker) show(ctx context.Context, r *room, text string, temporary bool, choices ...choice) {
	w.publishControls(ctx, r, controlPostText, temporary, controlGroup{text: text, choices: choices})
}

func (w *worker) showCommand(ctx context.Context, r *room, text string, choices ...choice) *interaction {
	return w.publishControls(ctx, r, text, true, controlGroup{choices: choices})
}

func (r *room) clearControls() {
	r.clearWizard()
	r.postID, r.commandRoot, r.commandGeneration, r.closeOperation = "", "", "", ""
	r.interaction = nil
}

const temporaryControlLifetime = 20 * time.Minute

func (w *worker) publishControls(ctx context.Context, r *room, message string, temporary bool, groups ...controlGroup) *interaction {
	r.clearWizard()
	owner := w.boundUser()
	if owner == "" {
		return nil
	}
	for range 2 {
		if !w.ensurePost(ctx, r, message, nil) {
			return nil
		}
		current := w.controlInteraction(owner, r, groups)
		if !propsFit(post{Props: current.props}) {
			_ = w.client.editPost(ctx, r.postID, "These controls exceed the post size limit.", map[string]any{"attachments": []attachment{}})
			r.interaction = nil
			return nil
		}
		if temporary {
			current.expires = time.Now().Add(temporaryControlLifetime)
		}
		err := w.client.editPost(ctx, r.postID, message, current.props)
		switch {
		case err == nil:
			r.interaction = current
			return current
		case w.controlPostUnavailable(ctx, r.postID, err):
			r.postID = ""
		default:
			if ctx.Err() == nil {
				w.service.deps.Logger.Warn("could not publish Mattermost controls", "error", err)
			}
			return nil
		}
	}
	return nil
}

const controlPostText = "Pandbox"

func (w *worker) controlPostUnavailable(ctx context.Context, id string, err error) bool {
	if errors.Is(err, statusError(http.StatusNotFound)) || hasPostError(err, http.StatusBadRequest, postEditTimeLimitError) {
		return true
	}
	if errors.Is(err, statusError(http.StatusForbidden)) {
		_, lookup := w.client.getPost(ctx, id)
		return hasPostError(lookup, http.StatusNotFound, missingPostError)
	}
	return false
}

func (w *worker) ensureControlPost(ctx context.Context, r *room) bool {
	return w.ensurePost(ctx, r, controlPostText, nil)
}

func (w *worker) ensurePost(ctx context.Context, r *room, message string, props map[string]any) bool {
	if r.postID != "" {
		return true
	}
	p, err := w.client.createPost(ctx, post{ChannelID: r.id, RootID: r.commandRoot, Message: message, Props: props})
	if err != nil || p.ID == "" {
		return false
	}
	r.postID = p.ID
	return true
}

func (w *worker) controlInteraction(owner string, r *room, groups []controlGroup) *interaction {
	current := &interaction{choices: make(map[string]choice)}
	attachments := make([]attachment, 0, len(groups))
	for _, group := range groups {
		card := attachment{Title: group.title, Text: group.text, Actions: make([]button, 0, len(group.choices))}
		if group.pendingMessage != "" {
			current.pendingMessage = group.pendingMessage
		}
		for _, item := range group.choices {
			id := rand.Text()
			action := button{ID: id, Name: buttonLabel(item.label), Type: "button", Integration: integration{
				URL: w.config.PublicURL + actionPath, Context: actionContext{Action: id, Signature: w.signature(owner, r.id, r.postID, id)},
			}}
			if group.selected != "" && item.label == group.selected {
				action.Style = "primary"
			}
			if group.pendingMessage != "" {
				action.Options = []buttonOption{{Text: "ActionExecutingMessage", Value: actionLoadingText}}
			}
			card.Actions = append(card.Actions, action)
			current.choices[id] = item
		}
		attachments = append(attachments, card)
	}
	current.props = map[string]any{"attachments": attachments}
	return current
}
