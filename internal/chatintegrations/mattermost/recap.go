package mattermost

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

func (w *worker) handleRecapPost(ctx context.Context, r *room, link Link, p post) bool {
	if p.RootID != "" || commandWord(p) != "recap" {
		return false
	}
	if p.ID == "" || !w.authorized(p.UserID) || !w.checkPostAccess(ctx, r) {
		return true
	}
	generation, err := w.service.deps.Links.MattermostLinkGeneration(ctx, link)
	if err != nil || generation == "" {
		w.say(ctx, r.id, "Pandbox could not verify this room’s link. The summary setting was not changed.")
		return true
	}
	admitted, full := w.service.commandPosts.Admit(chatintegrations.CommandPostKey{
		Instance: link.Instance, Channel: link.ChannelID, Conversation: link.ConversationID, Generation: generation, ID: p.ID,
	}, time.Now())
	if full {
		w.say(ctx, r.id, "Pandbox could not accept this recap command. Try a new post later.")
	}
	if admitted {
		w.toggleRecap(ctx, r, link, generation, p.UserID)
	}
	return true
}

func (w *worker) toggleRecap(ctx context.Context, r *room, link Link, generation, author string) {
	sandboxes, ok := w.service.deps.Sandboxes.(interface {
		Sandboxes
		SetRecapEnabled(context.Context, string, string, int64, bool) (session.Record, error)
	})
	if !ok {
		w.say(ctx, r.id, "Pandbox could not load this session’s summary setting.")
		return
	}
	room, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	if err != nil || room.ID != link.ConversationID || room.SessionID == "" || room.Status.Terminal() {
		w.say(ctx, r.id, "Pandbox could not load this room’s active session.")
		return
	}
	current, err := sandboxes.Get(ctx, w.owner, room.SessionID)
	if err != nil || !current.IsHeadless() || current.TaskDescription != "" {
		w.say(ctx, r.id, "Recap is unavailable for this session.")
		return
	}
	authority := outputAuthority{worker: w, checkpoints: roomCheckpoints{store: w.service.deps.Links, link: link},
		generation: generation, owner: author}
	if err := authority.checkIdentity(ctx); err != nil {
		return
	}
	saved, err := sandboxes.SetRecapEnabled(ctx, w.owner, room.SessionID, current.RecapSettingRevision, !recap.Enabled(current.RecapEnabled))
	if err != nil && !errors.Is(err, recap.ErrRevisionConflict) {
		w.say(ctx, r.id, "Pandbox could not confirm the recap setting. Check the session in Pandbox web.")
		return
	}
	r.presence.refresh()
	response := w.recapReply(saved.RecapEnabled)
	if err != nil {
		response = "The setting changed elsewhere. " + response
	}
	w.say(ctx, r.id, response)
}

func (w *worker) recapReply(enabled *bool) string {
	if !recap.Enabled(enabled) {
		return "Recap off for this session."
	}
	if w.channelHeader.current(w.ctx, w.config.ChannelHeaderMode).mode == credentials.ChannelHeaderFull {
		return "Recap on for this session. The summary appears in the channel header when it is ready."
	}
	return "Recap on for this session. It shows in Pandbox web."
}
