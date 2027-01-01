package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// WebInputText reads the provenance of an admitted message from its event.
func (event Event) WebInputText() string {
	if event.Type != EventUserInput || event.Data["from_web"] != true {
		return ""
	}
	text, _ := event.Data["text"].(string)
	return text
}

const (
	// eventTimeout bounds one event insert or read-back.
	eventTimeout = 10 * time.Second
)

// emit records one event and saves the state; it returns the save result.
// The event is written with the state (its outbox) and stored after it.
func (r *runner) emit(kind string, role Role, data map[string]any) error {
	r.record(kind, role, data)
	return r.save()
}

// emitInTurn is emit for an event the provider attributed to a turn itself;
// an empty turnID means the participant's running turn.
func (r *runner) emitInTurn(kind string, role Role, turnID string, data map[string]any) error {
	r.record(kind, role, data)
	if last := &r.unsent[len(r.unsent)-1]; turnID != "" && last.TurnID != turnID {
		before := eventSize(*last)
		last.TurnID = turnID
		r.sizeOutbox(eventSize(*last) - before)
	}
	return r.save()
}

// record queues one event without saving: the caller's next save stores it
// together with the state changes made meanwhile.
func (r *runner) record(kind string, role Role, data map[string]any) {
	r.conv.EventSeq++
	event := Event{ConversationID: r.conv.ID, Seq: r.conv.EventSeq, Type: kind, At: r.now(), Data: data, Full: true}
	if a := r.conv.Participant(role); a != nil {
		event.Role, event.Agent = role, a.Spec.Kind
		event.Generation, event.ExecutionID, event.TurnID = a.Generation, a.ExecutionID, a.TurnID
		if a.Spec.Kind == agents.Codex && authoredEvent(kind, data) {
			// These events are recorded on the author's generation. Its
			// Spec can already name a choice for a later process.
			selection := map[string]any{}
			if model := a.Confirmed.Model; model != nil && *model != "" {
				selection["model"] = *model
			}
			if effort := a.Confirmed.Effort; effort != nil && *effort != "" {
				selection["effort"] = *effort
			}
			if event.Data == nil {
				event.Data = map[string]any{}
			}
			event.Data["author_selection"] = selection
		}
	}
	r.unsent = append(r.unsent, event)
	r.sizeOutbox(eventSize(event))
}

// amendEvent completes the event recorded last with fields beside its data.
func (r *runner) amendEvent(change func(*Event)) {
	event := &r.unsent[len(r.unsent)-1]
	before := eventSize(*event)
	change(event)
	r.sizeOutbox(eventSize(*event) - before)
}

func authoredEvent(kind string, data map[string]any) bool {
	switch kind {
	case EventAgentText, EventAgentReasoning, EventAgentTodo, EventAgentTool, EventAgentCompact, EventMessage:
		return true
	case EventAgentTurn:
		return data["phase"] == "completed"
	default:
		return false
	}
}

// outboxLimit bounds the unsent events kept in the conversation document
// (Mongo holds 16 MiB): at it, output waits and new input is refused, while
// what a stop or an ending process records still fits.
const outboxLimit = 4 << 20

// sizeOutbox adds delta bytes to the unsent events' size and opens or
// closes the output gate.
func (r *runner) sizeOutbox(delta int) {
	r.outboxBytes = max(0, r.outboxBytes+delta)
	r.backlogged.Store(r.outboxBytes >= r.service.outboxLimit)
}

// eventSize is the stored size of one event. An event that cannot be
// encoded counts as a whole document: it closes the outbox gate instead of
// passing unbounded.
func eventSize(event Event) int {
	raw, err := bson.Marshal(event)
	if err != nil {
		return documentLimit
	}
	return len(raw)
}

// waitHeadroom holds an output reader while the outbox is at its bound: the
// runtime keeps the output, and it is read once the events are stored.
// held: the reader waited, counted in heldOutput from before the wait (the
// reader stops counting once it read its journal to its end again).
func (r *runner) waitHeadroom(ctx context.Context) (held, ok bool) {
	if !r.backlogged.Load() {
		return false, true
	}
	r.heldOutput.Add(1)
	for r.backlogged.Load() {
		select {
		case <-ctx.Done():
			return true, false
		case <-r.done:
			return true, false
		case <-time.After(streamRetryMin):
		}
	}
	return true, true
}

// insertEvent stores one event. After a failed insert the event is read back:
// a write whose acknowledgement was lost is already there.
func (r *runner) insertEvent(event Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), eventTimeout)
	defer cancel()
	err := r.service.repository.InsertConversationEvent(ctx, event)
	if err == nil || errors.Is(err, ErrEventEvicted) {
		return nil // stored, or stored before and removed by the history limit since
	}
	stored, readErr := r.service.repository.ConversationEventsAfter(ctx, r.conv.ID, event.Seq-1, 1)
	if readErr == nil && len(stored) == 1 && stored[0].Seq == event.Seq {
		if sameEvent(stored[0], event) {
			return nil // stored before: a lost acknowledgement or a replayed outbox
		}
		return fmt.Errorf("%w: another event is stored at seq %d", ErrConflict, event.Seq)
	}
	return err
}

// sameEvent compares a stored event with one of the outbox after the same
// storage round trip, so number and time encodings do not differ.
func sameEvent(stored, event Event) bool {
	normalized := func(e Event) []byte {
		raw, err := bson.Marshal(e)
		if err != nil {
			return nil
		}
		// Nested documents decode as maps, so encoding/json orders their
		// fields: Go maps are marshaled in no particular order.
		var back Event
		decoder := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(raw)))
		decoder.DefaultDocumentMap()
		if decoder.Decode(&back) != nil {
			return nil
		}
		back.At = back.At.UTC().Truncate(time.Millisecond)
		encoded, _ := json.Marshal(struct {
			Event
			ID         string
			FileExport *FileExportRef
			About      *MessageAbout
		}{back, back.ConversationID, back.FileExport, back.About})
		return encoded
	}
	a, b := normalized(stored), normalized(event)
	return a != nil && bytes.Equal(a, b)
}

// alignEvents runs once per adopted runner: a previous Manager may have
// stored events after the last saved EventSeq, so the unsent events move
// past them instead of reusing their sequences, and past every sequence
// the history limit removed. Only the sequence is read.
func (r *runner) alignEvents() error {
	base := r.conv.EventSeq - uint64(len(r.unsent))
	ctx, cancel := context.WithTimeout(context.Background(), eventTimeout)
	end, err := r.service.repository.ConversationEventsEnd(ctx, r.conv.ID)
	cancel()
	if err != nil {
		return err
	}
	last := max(base, end)
	for index := range r.unsent {
		r.unsent[index].Seq = last + uint64(index) + 1
	}
	r.conv.EventSeq = last + uint64(len(r.unsent))
	r.eventsAligned = true
	return nil
}
