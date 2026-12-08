package telegram

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func (w *worker) status(ctx context.Context, r *room, link Link) {
	current, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	if err != nil || current.ID != link.ConversationID || len(current.Participants) == 0 {
		w.say(ctx, r, "Pandbox did not answer; conversation status is unavailable. Try /status again.")
		return
	}
	name := chatintegrations.LookupRoomName(ctx, w.service.deps.Sandboxes, w.owner, current.SessionID)
	w.say(ctx, r, statusText(current.Snapshot(), name, time.Now())+r.deliveryStatus(link))
}

func (r *room) deliveryStatus(link Link) string {
	if blocked := r.deliveryDelay.Load(); blocked != nil && blocked.link == link {
		return fmt.Sprintf("\n\nChat delivery is delayed at conversation event %d (%s). Later output is waiting.", blocked.seq, blocked.class)
	}
	return ""
}

func statusText(snapshot conversation.Snapshot, name string, now time.Time) string {
	if name == "" || name == chatintegrations.UnnamedRoom {
		name = "This room"
	}
	var text strings.Builder
	for i, participant := range snapshot.Participants {
		if i > 0 {
			text.WriteString("\n\n")
		}
		agent := agentKindName(participant.Agent)
		if len(snapshot.Participants) == 2 {
			fmt.Fprintf(&text, "%s · %s", roleName(participant.Role), agent)
		} else {
			text.WriteString(agent + " Session Info")
		}
		chatintegrations.ParticipantStatusFields(participant, name, now, cardPlainText.Replace, func(label, value string, _ bool) {
			if value != "" {
				fmt.Fprintf(&text, "\n%s · %s", label, strings.Trim(value, "`"))
			}
		})
	}
	return text.String()
}
