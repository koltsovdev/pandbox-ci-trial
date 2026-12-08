package telegram

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

type recapSettings interface {
	Sandboxes
	SetRecapEnabled(context.Context, string, string, int64, bool) (session.Record, error)
}

func (w *worker) toggleRecap(ctx context.Context, r *room, target linkedRoom, messageID int64) {
	link := target.link
	admitted, full := w.service.commandPosts.Admit(chatintegrations.CommandPostKey{
		Instance: strconv.FormatInt(link.BotID, 10), Channel: strconv.FormatInt(link.ChatID, 10),
		Conversation: link.ConversationID, Generation: target.generation, ID: strconv.FormatInt(messageID, 10),
	}, time.Now())
	if full {
		w.sayToLink(ctx, r, target, "Pandbox could not accept this recap command. Try a new post later.")
	}
	if !admitted {
		return
	}
	sandboxes, ok := w.service.deps.Sandboxes.(recapSettings)
	if !ok {
		w.sayToLink(ctx, r, target, "Pandbox could not load this session’s summary setting.")
		return
	}
	room, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	if err != nil || room.ID != link.ConversationID || room.SessionID == "" || room.Status.Terminal() {
		w.sayToLink(ctx, r, target, "Pandbox could not load this room’s active session.")
		return
	}
	current, err := sandboxes.Get(ctx, w.owner, room.SessionID)
	if err != nil || !current.IsHeadless() || current.TaskDescription != "" {
		w.sayToLink(ctx, r, target, "Recap is unavailable for this session.")
		return
	}
	if w.authorize(ctx, link, target.generation) != nil {
		return
	}
	saved, err := sandboxes.SetRecapEnabled(ctx, w.owner, room.SessionID, current.RecapSettingRevision, !recap.Enabled(current.RecapEnabled))
	if err != nil && !errors.Is(err, recap.ErrRevisionConflict) {
		w.sayToLink(ctx, r, target, "Pandbox could not confirm the recap setting. Check the session in Pandbox web.")
		return
	}
	r.presence.refresh()
	response := "Recap off for this session."
	if recap.Enabled(saved.RecapEnabled) {
		response = "Recap on for this session. It shows in Pandbox web."
		if mode, _ := w.currentStatusCardPolicy(); mode == credentials.ChannelHeaderFull {
			response = "Recap on for this session. The summary appears in the pinned status card when it is ready."
		}
	}
	if err != nil {
		response = "The setting changed elsewhere. " + response
	}
	w.sayToLink(ctx, r, target, response)
}
