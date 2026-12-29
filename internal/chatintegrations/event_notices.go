package chatintegrations

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const SandboxRecoveryRequired = "sandbox_recovery_required"

const SandboxClosedNotice = "The sandbox was closed. The connection has ended."

const sandboxDeleteIncompleteNotice = "The sandbox deletion did not finish. The conversation has stopped."

const sandboxDeletionReadTimeout = time.Second

func SandboxDeletionNotice(event conversation.Event) string {
	if event.Type != conversation.EventConversationStatus || event.Data["status"] != string(conversation.StatusStopped) {
		return ""
	}
	switch event.Data["reason"] {
	case conversation.ReasonSandboxClosed:
		return SandboxClosedNotice
	case conversation.ReasonSandboxDeleteIncomplete:
		return sandboxDeleteIncompleteNotice
	default:
		return ""
	}
}

// ResolveSandboxDeletionEvent lets a successful deletion replace its stop
// notices with one line. Until the outcome is stored, the delivery reader
// waits at the original sequence and retries against a fresh snapshot.
func ResolveSandboxDeletionEvent(ctx context.Context, current conversation.Conversation, event conversation.Event,
	readConversation func(context.Context, string) (conversation.Conversation, error),
) (resolved conversation.Event, pending bool) {
	if event.Data["reason"] != conversation.ReasonSandboxClosed || (event.Type != conversation.EventMessageUnknown &&
		(event.Type != conversation.EventAgentTurn || event.Data["phase"] != "completed")) {
		return event, false
	}
	if !current.Status.Terminal() {
		read, cancel := context.WithTimeout(ctx, sandboxDeletionReadTimeout)
		defer cancel()
		stored, err := readConversation(read, current.ID)
		if !errors.Is(err, conversation.ErrNotFound) && (err != nil || !stored.Status.Terminal()) {
			return event, true
		}
		current = stored
	}
	if current.Status != conversation.StatusStopped || current.StatusReason != conversation.ReasonSandboxClosed {
		event.Data = maps.Clone(event.Data)
		event.Data["reason"] = conversation.ReasonProcessStopped
	}
	return event, false
}

// AgentDisplayName describes an agent named in a notice. AuthorLabel
// separately controls the optional author line on an outgoing message.
func AgentDisplayName(spec conversation.AgentSpec) string {
	agent, ok := agents.Lookup(spec.Kind)
	if !ok {
		return "Agent"
	}
	name := agent.Label
	if model, ok := agent.Model(spec.Model); ok {
		name += " " + model.Label
	} else if spec.Model != "" {
		name += " " + spec.Model
	}
	if effort, ok := agent.Effort(spec.Effort); ok {
		name += " · " + effort.Label
	} else if spec.Effort != "" {
		name += " · " + spec.Effort
	}
	return name
}

func EventDocument(raw any) map[string]any {
	switch value := raw.(type) {
	case map[string]any:
		return value
	case bson.M:
		return value
	case bson.D:
		data := make(map[string]any, len(value))
		for _, field := range value {
			data[field.Key] = field.Value
		}
		return data
	default:
		return nil
	}
}

func PairMessageRoles(current conversation.Conversation, event conversation.Event) (from, to conversation.Role, ok bool) {
	source, _ := event.Data["from"].(string)
	target, _ := event.Data["to"].(string)
	from, to = conversation.Role(source), conversation.Role(target)
	return from, to, current.Paired() && from.Valid() && to == from.Other() && event.Role == from
}

// SandboxMessageHeader uses only recorded display names. Older records
// without either name cannot identify a destination for this notice.
func SandboxMessageHeader(event conversation.Event) string {
	from, _ := EventDocument(event.Data["from"])["sandbox"].(string)
	to, _ := EventDocument(event.Data["to"])["sandbox"].(string)
	if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" {
		return ""
	}
	text := from + " → " + to
	if event.Data["admission"] == "unconfirmed" {
		text += " (Pandbox could not confirm that it was admitted)"
	}
	return text
}

func DeliveryReason(reason string) string {
	if reason == SandboxRecoveryRequired {
		return "the sandbox could not be recovered automatically"
	}
	return strings.ReplaceAll(reason, "_", " ")
}

func NeedsOwnerDeliveryNotice(event conversation.Event) bool {
	if event.Data["reason"] == conversation.ReasonSandboxClosed {
		return false
	}
	return event.Type == conversation.EventMessageUnknown ||
		event.Type == conversation.EventMessageDropped && event.Data["reason"] == SandboxRecoveryRequired
}

func OwnerDeliveryNotice(current conversation.Conversation, message conversation.Message, event conversation.Event, reason string) string {
	if message.From != "" {
		return ""
	}
	target := "the agent"
	if current.Paired() {
		target = "the primary agent"
		if message.To == conversation.Peer {
			target = "the peer"
		}
	}
	if event.Type == conversation.EventMessageUnknown {
		if message.Outside != nil {
			raw, _ := event.Data["reason"].(string)
			reason = strings.ReplaceAll(raw, "_", " ")
		}
		if reason == "" {
			reason = "no confirmation"
		}
		return "A message to " + target + " has an unknown outcome (" + reason +
			"): it may have reached the agent and is not sent again. Check before you repeat it."
	}
	return "A message to " + target +
		" was not delivered: its sandbox could not be recovered automatically. Send it again as a new message once the problem is solved."
}

// PairMessageRefusal distinguishes an independent unavailable notice from
// a refusal that belongs to the sender's activity.
func PairMessageRefusal(current conversation.Conversation, event conversation.Event) (text string, followsSender bool) {
	from, to, ok := PairMessageRoles(current, event)
	if !ok {
		return "", false
	}
	recipient := AgentDisplayName(current.View(to).Spec)
	if event.Data["code"] == "peer_unavailable" {
		sender := AgentDisplayName(current.View(from).Spec)
		return fmt.Sprintf("%s could not reach %s: it is unavailable. %s continues on its own.", sender, recipient, sender), false
	}
	reason, _ := event.Data["reason"].(string)
	return "Message to " + recipient + " refused: " + reason, true
}

func AgentWaitingNotice(name, cause string) string {
	var detail string
	switch cause {
	case "sandbox_not_ready":
		detail = "its sandbox is not ready"
	case "capacity":
		detail = "no execution slot is free"
	case "start_unresolved":
		detail = "checking whether its last start was accepted"
	default:
		detail = strings.ReplaceAll(cause, "_", " ")
	}
	text := name + " is waiting to start: " + detail + "."
	if cause != "start_unresolved" {
		text += " Messages to it are kept while it waits."
	}
	return text
}

func AgentRestartNotice(name, reason string) string {
	if reason == "" || reason == "process_exited" {
		return name + " stopped unexpectedly and is restarting with its conversation."
	}
	return name + " is restarting with its conversation (" + strings.ReplaceAll(reason, "_", " ") + ")."
}

func AgentUnavailableNotice(name, reason string, role conversation.Role, peerHint string) string {
	if reason == SandboxRecoveryRequired {
		return name + " is unavailable: its sandbox could not be recovered automatically. Messages to it are not delivered; send a new message once the problem is solved."
	}
	text := name + " is unavailable (" + strings.ReplaceAll(reason, "_", " ") + ")."
	if role == conversation.Peer {
		return text + " The primary agent continues alone; " + peerHint
	}
	return text + " Your next message tries to start it again."
}
