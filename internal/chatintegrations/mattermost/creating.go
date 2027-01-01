package mattermost

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// CreatedRooms finds accepted creates and attaches their original input and
// output positions in the same write as the channel link.
type CreatedRooms interface {
	MattermostCreatedRooms(context.Context, string, conversation.MattermostBinding, string) ([]Link, error)
	InsertMattermostCreatedLink(context.Context, Link, uint64, InputPosition) error
}

func (w *worker) creationBinding() conversation.MattermostBinding {
	return conversation.MattermostBinding{Instance: w.server, BindingID: w.scope.ID, UserID: w.boundUser()}
}

func (w *worker) prepareCreateOrigin(ctx context.Context, r *room) (*conversation.MattermostOrigin, error) {
	binding := w.creationBinding()
	if binding.UserID == "" {
		return nil, errRoomAccessDenied
	}
	position, err := w.newestInputPosition(ctx, r.id)
	if err != nil {
		return nil, err
	}
	if err := w.checkRoomAccess(ctx, r); err != nil || !w.authorized(binding.UserID) {
		if err == nil {
			err = errRoomAccessDenied
		}
		return nil, err
	}
	return &conversation.MattermostOrigin{MattermostBinding: binding, ChannelID: r.id,
		ReadPosition: conversation.MattermostInputPosition(position)}, nil
}

func (w *worker) recoverCreatedRooms(ctx context.Context) {
	store, ok := w.service.deps.Links.(CreatedRooms)
	binding := w.creationBinding()
	if !ok || binding.UserID == "" {
		return
	}
	candidates, err := store.MattermostCreatedRooms(ctx, w.owner, binding, "")
	if err != nil {
		if ctx.Err() == nil {
			w.service.deps.Logger.Warn("could not discover accepted Mattermost rooms", "error", err)
		}
		return
	}
	for _, candidate := range candidates {
		r := w.room(candidate.ChannelID)
		r.mu.Lock()
		_, err := w.recoverCreatedRoom(ctx, r, store, candidate)
		r.mu.Unlock()
		if err != nil && ctx.Err() == nil && !errors.Is(err, errRoomAccessDenied) && !errors.Is(err, delivery.ErrLinkChanged) {
			w.service.deps.Logger.Warn("could not attach accepted Mattermost room", "room", candidate.ConversationID, "error", err)
		}
	}
}

// Caller holds the room lock. Check now as well as during discovery so a
// repeated new command cannot create a second room in the recovery window.
func (w *worker) recoverChannelCreation(ctx context.Context, r *room, store CreatedRooms) (bool, error) {
	binding := w.creationBinding()
	if binding.UserID == "" {
		return false, errRoomAccessDenied
	}
	candidates, err := store.MattermostCreatedRooms(ctx, w.owner, binding, r.id)
	if err != nil {
		return false, err
	}
	for _, candidate := range candidates {
		if linked, err := w.recoverCreatedRoom(ctx, r, store, candidate); err != nil || linked {
			return linked, err
		}
	}
	return false, nil
}

func (w *worker) recoverCreatedRoom(ctx context.Context, r *room, store CreatedRooms, candidate Link) (bool, error) {
	if candidate.Instance != w.server || candidate.ChannelID != r.id || candidate.ConversationID == "" {
		return false, delivery.ErrLinkChanged
	}
	linked, err := w.link(ctx, r)
	if err == nil {
		if linked == candidate {
			return true, nil
		}
		if err := w.retireCompetingCreation(ctx, r, linked, candidate); err != nil {
			return false, err
		}
		return false, delivery.ErrLinkChanged
	}
	if !errors.Is(err, ErrNoLink) {
		return false, err
	}
	if err := w.checkRoomAccess(ctx, r); err != nil {
		return false, err
	}
	created, err := w.service.deps.Conversations.Get(ctx, w.owner, candidate.ConversationID)
	if errors.Is(err, conversation.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if created.ID != candidate.ConversationID || created.Status != conversation.StatusProvisioning && created.Status != conversation.StatusActive ||
		created.StopStatus != "" {
		return false, nil
	}
	if err := w.attachCreatedRoom(ctx, r, store, created); err != nil {
		if errors.Is(err, chatintegrations.ErrConversationLinked) {
			return false, nil
		}
		return false, err
	}
	w.finishRoomPresentation(ctx, r, created)
	return true, nil
}

func (w *worker) attachCreatedRoom(ctx context.Context, r *room, store CreatedRooms, created conversation.Conversation) error {
	origin := created.MattermostOrigin
	binding := w.creationBinding()
	if created.ID == "" || created.OwnerID != w.owner || origin == nil || origin.ChannelID != r.id ||
		binding.UserID == "" || origin.MattermostBinding != binding {
		return errRoomAccessDenied
	}
	if err := w.checkRoomAccess(ctx, r); err != nil || !w.authorized(binding.UserID) {
		if err == nil {
			err = errRoomAccessDenied
		}
		return err
	}
	link := Link{Instance: w.server, ChannelID: r.id, ConversationID: created.ID}
	insert := func(ctx context.Context, current conversation.Conversation) error {
		if current.MattermostOrigin == nil || *current.MattermostOrigin != *origin || !w.authorized(binding.UserID) {
			return conversation.ErrMattermostAttachRefused
		}
		return store.InsertMattermostCreatedLink(ctx, link, origin.DeliveredSeq, InputPosition(origin.ReadPosition))
	}
	var err error
	if connections := w.service.deps.Connections; connections != nil {
		err = connections.UnderUnlinkedSandbox(ctx, w.owner, created, insert)
	} else {
		err = insert(ctx, created)
	}
	if err == nil {
		return nil
	}
	// The insert may have landed before its response was lost. Only the
	// exact conversation can make this an acknowledged attachment.
	lookup, cancel := context.WithTimeout(w.ctx, inboundTimeout)
	defer cancel()
	current, lookupErr := w.link(lookup, r)
	if lookupErr == nil && current == link && w.authorized(binding.UserID) {
		return nil
	}
	if lookupErr == nil && current != link {
		if err := w.retireCompetingCreation(lookup, r, current, link); err != nil {
			return err
		}
		return conversation.ErrMattermostAttachRefused
	}
	if errors.Is(lookupErr, ErrNoLink) && errors.Is(err, chatintegrations.ErrConversationLinked) && w.authorized(binding.UserID) {
		if _, retireErr := w.service.deps.Connections.ConfirmOriginRetired(lookup, w.owner, created.ID); retireErr != nil {
			return retireErr
		}
		return errors.Join(conversation.ErrMattermostAttachRefused, err)
	}
	return err
}

// The caller holds the channel lock and has read the exact competing link.
func (w *worker) retireCompetingCreation(ctx context.Context, r *room, linked, candidate Link) error {
	if linked.Instance != w.server || linked.ChannelID != r.id || linked.ConversationID == "" ||
		candidate.Instance != linked.Instance || candidate.ChannelID != linked.ChannelID ||
		candidate.ConversationID == "" || candidate.ConversationID == linked.ConversationID {
		return delivery.ErrLinkChanged
	}
	binding := w.creationBinding()
	if binding.UserID == "" {
		return errRoomAccessDenied
	}
	created, err := w.service.deps.Conversations.Get(ctx, w.owner, candidate.ConversationID)
	if errors.Is(err, conversation.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	origin := created.MattermostOrigin
	if created.ID != candidate.ConversationID || created.OwnerID != w.owner || origin == nil ||
		origin.ChannelID != r.id || origin.MattermostBinding != binding {
		return nil
	}
	if !w.authorized(binding.UserID) {
		return errRoomAccessDenied
	}
	if err := w.service.deps.Conversations.RetireMattermostOrigin(ctx, w.owner, created.ID, *origin); err != nil {
		return err
	}
	w.service.deps.Logger.Warn("Mattermost channel already linked; accepted room retained without a channel link",
		"channel", r.id, "accepted_room", created.ID, "linked_room", linked.ConversationID)
	return nil
}

// Keep the confirmed link until all its competing accepted origins have been
// retired. Otherwise discovery could adopt a losing room just after Close.
func (w *worker) unlinkClosedRoom(ctx context.Context, r *room, link Link, generation string) error {
	current, err := w.link(ctx, r)
	if errors.Is(err, ErrNoLink) {
		return nil
	}
	if err != nil {
		return err
	}
	if current != link {
		return delivery.ErrLinkChanged
	}
	if err := w.verifyClosedRoomGeneration(ctx, r, link, generation); err != nil {
		return err
	}
	if err := w.retireCompetingCreations(ctx, r, link); err != nil {
		return err
	}
	w.clearLinkPresence(ctx, r, link, generation)
	if err := w.verifyClosedRoomGeneration(ctx, r, link, generation); err != nil {
		return err
	}
	if err := w.service.deps.Links.DeleteMattermostLink(ctx, link, generation); err != nil {
		return err
	}
	r.writtenHeader.Store(nil)
	return nil
}

func (w *worker) retireCompetingCreations(ctx context.Context, r *room, link Link) error {
	if store, ok := w.service.deps.Links.(CreatedRooms); ok {
		binding := w.creationBinding()
		if binding.UserID == "" {
			return errRoomAccessDenied
		}
		candidates, err := store.MattermostCreatedRooms(ctx, w.owner, binding, r.id)
		if err != nil {
			return err
		}
		for _, candidate := range candidates {
			if candidate == link {
				continue
			}
			if err := w.retireCompetingCreation(ctx, r, link, candidate); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *worker) clearLinkPresence(ctx context.Context, r *room, link Link, generation string) {
	observer := r.presence
	r.stopPresence()
	w.clearClosedChannelHeader(ctx, r, link, generation)
	w.clearClosedRoomIndicator(ctx, r, link, generation, observer)
}

func (w *worker) verifyClosedRoomGeneration(ctx context.Context, r *room, link Link, generation string) error {
	current, err := w.roomGeneration(ctx, r, link)
	if err != nil {
		return err
	}
	if current != generation {
		return delivery.ErrLinkChanged
	}
	return nil
}

func (w *worker) clearClosedRoomIndicator(ctx context.Context, r *room, link Link, generation string, observer *linkedRoomPresence) {
	var writer *roomPresence
	if observer != nil && observer.generation == generation {
		writer = observer.view
	} else {
		writer = w.roomPresenceWriter(&outputAuthority{
			worker: w, checkpoints: roomCheckpoints{store: w.service.deps.Links, link: link},
			generation: generation, owner: w.boundUser(),
		})
		writer.ccWarnings = r.ccWarningsFor(generation)
	}
	// Bound the indicator read and clear while leaving time to confirm
	// the generation and unlink even when Mattermost does not answer.
	budget := roomPresenceTimeout
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	clearCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	writer.clearCcSession(clearCtx)
}
