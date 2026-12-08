package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strings"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// errNotRebuilt: a stored write cannot be rebuilt as it was.
var errNotRebuilt = errors.New("the stored write cannot be rebuilt")

// rebuild is the stored write of a sending message, byte for byte: its
// payload encoded by its descriptor, checked against the stored digest. An
// unknown encoder or other bytes are errNotRebuilt and never written; a
// payload read that failed is another error.
func (r *runner) rebuild(entry *InboxEntry) ([]byte, error) {
	send := entry.Send
	if send.Encoder != encoderV1 || send.InputSeq == 0 || send.Digest == "" {
		return nil, errNotRebuilt
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	payload, err := r.service.repository.MessagePayload(ctx, r.conv.ID, entry.ID, send.PayloadRef)
	cancel()
	if err != nil {
		return nil, err
	}
	data := r.encode(payload, *send)
	if digestOf(data) != send.Digest {
		r.service.logger.Error("conversation message cannot be written again as it was", "conversation_id", r.conv.ID, "message_id", entry.ID)
		return nil, errNotRebuilt
	}
	return data, nil
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// encode is exactly what a sending message writes to its process: it
// depends on the payload and the descriptor only.
func (r *runner) encode(payload MessagePayload, send SendDescriptor) []byte {
	text := payload.Text
	if payload.From != "" {
		text = send.SenderLabel + "\n" + text
	}
	switch send.Method {
	case "turn/start":
		return codexRequest(send.RPCID, send.Method, codexTurnStart(send.NativeConversationID, send.ClientMessageID, text))
	case "turn/steer":
		return codexRequest(send.RPCID, send.Method, codexTurnSteer(send.NativeConversationID, send.TargetTurn, send.ClientMessageID, text))
	}
	// An agent's message, the partner's or another sandbox's (its label is
	// in its stored text), is never the user's input.
	return claudeInputWith(send.NativeConversationID, send.ClientMessageID, text, payload.From != "" || payload.Outside != nil, send.Priority)
}

// encodedSize is the largest live input a message of text from sender
// (empty: the user) to role can become (Codex: a steer, the larger of its
// two requests). The provider's IDs (session or thread, the target turn)
// are not known yet or may change: each is taken at its bound, with every
// byte at its largest JSON escape (\u0000); the request ID at its largest.
func (r *runner) encodedSize(role, sender Role, text string) int {
	a := r.conv.Participant(role)
	worst := strings.Repeat("\x00", idLimit)
	payload := MessagePayload{Text: text, From: sender}
	send := SendDescriptor{ClientMessageID: newMessageID(), NativeConversationID: worst, RPCID: math.MaxInt64, Method: "user", Priority: "next"}
	if sender != "" {
		send.SenderLabel = senderLabel(r.conv.Participant(sender).Spec.Kind, sender)
	}
	if a.Spec.Kind == agents.Codex {
		send.Method, send.TargetTurn = "turn/steer", worst
	}
	return len(r.encode(payload, send))
}
