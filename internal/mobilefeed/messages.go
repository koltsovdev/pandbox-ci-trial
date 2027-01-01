package mobilefeed

import (
	"cmp"
	"fmt"
	"strings"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

var messageOrigins = []string{c.EventUserInput, c.EventMessage, c.EventSandboxMessage}
var deliveries = []string{c.EventMessageSending, c.EventMessageDelivered, c.EventMessageRequeued, c.EventMessageDropped, c.EventMessageUnknown}

func (r *read) message(id string) (*v.FeedItem, error) {
	if id == "" {
		return nil, nil
	}
	// All phases resolve against the same frozen interval. Cache missing
	// origins too, since several retained phases can refer to an expired one.
	if item, ok := r.messages[id]; ok {
		return item, nil
	}
	item, err := r.resolveMessage(id)
	if err == nil {
		if r.messages == nil {
			r.messages = make(map[string]*v.FeedItem)
		}
		r.messages[id] = item
	}
	return item, err
}

func (r *read) resolveMessage(id string) (*v.FeedItem, error) {
	first, err := r.store.FeedMessageEvent(r.ctx, r.budget, r.id, id, messageOrigins, r.floor, r.through, false)
	if err != nil || first == nil {
		return nil, err
	}
	i := row(*first, v.FeedUserMessage, "Your message")
	i.ID = "m:" + id
	d := first.Data
	m := v.FeedMessageData{ID: id, To: str(d, "to"), From: str(d, "from"), State: c.MessageAccepted, Revision: 1, Delivery: str(d, "delivery"),
		AcceptedAt: i.At, ClientRef: str(d, "client_ref"), QuestionNumber: numberField(d, "question_id")}
	edit, err := r.store.FeedMessageEvent(r.ctx, r.budget, r.id, id, []string{c.EventMessageEdited}, first.Seq, r.through, true)
	if err != nil {
		return nil, err
	}
	content := d
	if edit != nil {
		revise(&i, *edit)
		content = edit.Data
		m.Revision = max(1, int(numberField(content, "revision")))
	}
	if err = r.delivery(&i, &m); err != nil {
		return nil, err
	}
	i.State = m.State
	i.Visibility = visibility(v.FeedShowPeers)
	if first.Type == c.EventSandboxMessage {
		direction := str(d, "direction")
		other := object(d["from"])
		i.Kind, i.FallbackText = v.FeedSandboxMessage, "Message from another sandbox"
		if direction == v.FeedSandboxSent {
			other = object(d["to"])
			i.State, i.FallbackText = v.Code(str(d, "admission")), "Message to another sandbox"
		} else {
			i.Role, i.Agent, i.Generation, i.TurnID = "", "", 0, ""
		}
		data := &v.FeedSandboxMessageData{Direction: direction, Sandbox: str(other, "sandbox"), Agent: v.Code(str(other, "agent")), MessageID: id, Text: str(content, "text"), Admission: v.Code(str(d, "admission"))}
		if edit != nil && direction == v.FeedSandboxReceived {
			text, ok := c.SplitOutsideLabel(data.Text, c.OutsideOrigin{Sandbox: data.Sandbox, Agent: data.Agent})
			if ok {
				data.Text = text
			} else {
				data.Text = ""
				markComposed(&i)
			}
		}
		i.Data = data
		fitText(&i, &data.Text, &data.Truncated)
		i.Data = *data
		return &i, nil
	}
	if first.Type == c.EventMessage {
		i.Kind, i.FallbackText = v.FeedAgentMessage, "Message between the agents"
	} else {
		i.Role, i.Agent, i.Generation, i.TurnID = "", "", 0, ""
		i.Visibility = visibility(v.FeedShowInput)
		if m.QuestionNumber > 0 {
			if d["from_web"] == true {
				// Both answers and merge decisions carry question_id. The card
				// can expire before the message, so keep this label independent of it.
				i.FallbackText = fmt.Sprintf("Your response to card #%d", m.QuestionNumber)
			} else {
				i.Visibility = visibility(v.FeedShowSystem)
				i.FallbackText = fmt.Sprintf("Pandbox update for merge request #%d", m.QuestionNumber)
			}
		}
	}
	if edit == nil {
		// An edited text may say something else than the decision it replaced.
		m.MessageAbout = first.About
	}
	m.Text, m.Attachments, m.Incomplete = messageText(content)
	if m.Incomplete != nil && m.Text == "" {
		i.FallbackText = "Message text unavailable. See the attached file."
	}
	i.Data = &m
	fitText(&i, &m.Text, &m.Truncated)
	i.Data = m
	return &i, nil
}

func markComposed(i *v.FeedItem) {
	i.Incomplete = &v.Incomplete{ReasonCode: v.IncompleteTextComposed}
	i.FallbackText = "Message text unavailable"
}

func (r *read) delivery(i *v.FeedItem, m *v.FeedMessageData) error {
	last, err := r.store.FeedMessageEvent(r.ctx, r.budget, r.id, m.ID, deliveries, i.OriginSeq, r.through, true)
	if err != nil || last == nil {
		return err
	}
	revise(i, *last)
	when := last.At.UTC()
	reason := v.Code(str(last.Data, "reason"))
	switch last.Type {
	case c.EventMessageRequeued:
		return nil
	case c.EventMessageSending:
		m.State, m.SentAt = c.MessageSending, &when
		return nil
	case c.EventMessageDelivered:
		m.State, m.DeliveredAt, m.TurnID = c.MessageDelivered, &when, str(last.Data, "turn_id")
	case c.EventMessageUnknown:
		m.State, m.StateReason = c.MessageUnknown, reason
	case c.EventMessageDropped:
		m.State, m.StateReason = c.MessageFailed, reason
		if reason == "canceled" || reason == "controlled_turn_stopped" {
			m.State = c.MessageCanceled
		}
	}
	previous, err := r.store.FeedMessageEvent(r.ctx, r.budget, r.id, m.ID, []string{c.EventMessageSending, c.EventMessageRequeued}, i.OriginSeq, last.Seq-1, true)
	if previous != nil && previous.Type == c.EventMessageSending {
		sent := previous.At.UTC()
		m.SentAt = &sent
	}
	return err
}

// Never copy the composed agent input when an attachment block is damaged.
// Only the exact suffix or the unambiguous start of V1's block separates text.
func messageText(d map[string]any) (string, []v.Attachment, *v.Incomplete) {
	text := str(d, "text")
	views := []v.Attachment{}
	var files []c.FileAttachment
	valid := true
	add := func(field map[string]any) {
		name, ok := session.AttachmentName(str(field, "file"))
		if !ok || name != str(field, "file") || len(views) >= c.MaxMessageAttachments {
			valid = false
			return
		}
		views = append(views, v.FromAttachment(name))
		files = append(files, c.FileAttachment{File: name, Path: cmp.Or(str(field, "path"), session.AttachmentPath(name))})
	}
	switch values := d["attachments"].(type) {
	case nil:
	case []map[string]any:
		for _, entry := range values {
			add(entry)
		}
	case bson.A:
		for _, entry := range values {
			add(object(entry))
		}
	case []any:
		for _, entry := range values {
			add(object(entry))
		}
	default:
		valid = false
	}
	if valid {
		if user, exact := c.SplitComposedText(text, files); exact {
			return user, views, nil
		}
	}
	prefix, _, found := strings.Cut(text, c.AttachmentHeader)
	if !found {
		prefix = ""
	}
	return prefix, views, &v.Incomplete{ReasonCode: v.IncompleteTextComposed}
}
