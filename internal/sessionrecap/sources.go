package sessionrecap

import (
	"context"
	"strings"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type sourceBindings struct {
	threads      []string
	executionID  string
	terminals    map[string][]terminal.Record
	conversation *recap.ConversationSource
}

type recapConversationRepository interface {
	RecapConversationSource(context.Context, string, string) (recap.ConversationSource, error)
	SaveConversationRecap(context.Context, session.Record, recap.ConversationSource, *recap.Record) (bool, error)
}

func (b sourceBindings) cadenceMarkers(s session.Record) map[string][]string {
	markers := map[string][]string{}
	for _, thread := range b.threads {
		for _, target := range b.targets(s, recap.Source{ThreadID: thread}) {
			rec := target.previous
			if rec != nil && rec.ThreadID == thread && rec.Cadence != nil && rec.Cadence.LastCompleted != "" {
				markers[thread] = append(markers[thread], rec.Cadence.LastCompleted)
			}
		}
	}
	return markers
}

func threadID(binding string) string {
	parts := strings.Split(binding, ":")
	return parts[len(parts)-1]
}

func (w *Worker) resolveSources(ctx context.Context, s session.Record) (sourceBindings, error) {
	bindings := sourceBindings{terminals: map[string][]terminal.Record{}}
	if s.IsHeadless() {
		if !recap.Enabled(s.RecapEnabled) {
			return bindings, nil
		}
		if repository, ok := w.Repository.(recapConversationRepository); ok {
			source, err := repository.RecapConversationSource(ctx, s.OwnerID, s.ID)
			if err != nil {
				return bindings, err
			}
			bindings.conversation = &source
			if source.ID != "" {
				bindings.threads = conversationThreads(source)
				return bindings, nil
			}
		}
		id, thread, err := w.headlessThread(ctx, s)
		if thread != "" {
			bindings.executionID, bindings.threads = id, []string{thread}
		}
		return bindings, err
	}
	records, err := w.Repository.ListTerminals(ctx, s.ID)
	for _, t := range records {
		if t.State == terminal.StateRunning && agents.IsAgent(t.LaunchKind) && recap.Enabled(t.RecapEnabled) && t.Agent != nil && t.Agent.Binding != "" {
			id := recapAgents[t.Agent.Kind].prefix + threadID(t.Agent.Binding)
			if len(bindings.terminals[id]) == 0 {
				bindings.threads = append(bindings.threads, id)
			}
			bindings.terminals[id] = append(bindings.terminals[id], t)
		}
	}
	return bindings, err
}

func nativeRecapThread(agent recap.AgentSource) string {
	provider, ok := recapAgents[agent.Kind]
	if !ok || !validThread.MatchString(agent.Thread) {
		return ""
	}
	return provider.prefix + agent.Thread
}

func conversationThreads(source recap.ConversationSource) []string {
	primary := nativeRecapThread(source.Primary)
	if primary == "" || source.Stopping {
		return nil
	}
	threads := []string{primary}
	if source.Peer.Kind != "" || source.Peer.Thread != "" {
		peer := nativeRecapThread(source.Peer)
		if peer == "" {
			return nil
		}
		if peer != primary {
			threads = append(threads, peer)
		}
	}
	return threads
}

// Re-read the bound source after inference, including newly arrived steering.
func (w *Worker) sourceUnchanged(ctx context.Context, s session.Record, bindings sourceBindings, source recap.Source) (bool, error) {
	fresh, err := w.readSources(ctx, s, bindings, nil)
	if err != nil {
		return false, err
	}
	for _, f := range fresh {
		if f.ThreadID != source.ThreadID || f.Revision != source.Revision {
			continue
		}
		if bindings.executionID == "" {
			return true, nil
		}
		id, thread, err := w.headlessThread(ctx, s)
		return err == nil && id == bindings.executionID && thread == source.ThreadID, err
	}
	return false, nil
}
