package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	wizardRecentLimit        = 3
	wizardRecentSummaryLimit = 820 // Leave space for every row and the wizard controls.
)

type wizardRecents struct {
	rows    []wizardRecent
	warning string
}

type wizardRecent struct {
	config      conversation.Configuration
	summary     string
	unavailable string
}

func (list wizardRecents) key() string {
	var configs []conversation.Configuration
	for _, row := range list.rows {
		configs = append(configs, row.config)
	}
	encoded, _ := json.Marshal(configs)
	return string(encoded)
}

func (w *worker) readWizardRecents(ctx context.Context) wizardRecents {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	entries, err := w.service.deps.Conversations.RecentConfigurations(ctx, w.owner)
	if err != nil {
		return wizardRecents{warning: "Recent configurations are unavailable."}
	}
	var recent wizardRecents
	if len(entries) == 0 {
		return recent
	}
	catalog := w.wizardCatalog(ctx)
	type repositoryResult struct{ label, unavailable string }
	repositories := make(map[string]repositoryResult)
	for _, entry := range entries[:min(len(entries), wizardRecentLimit)] {
		_, rejection := catalog.prepare(entry.Configuration)
		unavailable := ""
		if rejection != nil {
			unavailable = rejection.reason
		}
		repo, found := repositories[entry.RepositoryID]
		if !found {
			var err error
			repo.label, err = w.wizardRepository(ctx, entry.RepositoryID)
			if err != nil {
				if wizardRepositoryRefusal(err) {
					repo.unavailable = "Repository unavailable; choose through Next"
				} else {
					repo.unavailable = "Repository availability could not be checked"
				}
			}
			repositories[entry.RepositoryID] = repo
		}
		if unavailable == "" {
			unavailable = repo.unavailable
		}
		recent.rows = append(recent.rows, wizardRecent{entry.Configuration, wizardSummary(entry.Configuration, catalog, repo.label), unavailable})
	}
	return recent
}

func (w *worker) wizardRepository(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "no repository", nil
	}
	if w.service.deps.Repositories == nil {
		return "Saved repository", repositories.ErrUnavailable
	}
	repo, err := w.service.deps.Repositories.Get(ctx, w.owner, id)
	if err != nil {
		return "Saved repository", err
	}
	return chatintegrations.RepositoryLabel(repo), nil
}

func wizardSummary(config conversation.Configuration, catalog wizardCatalog, repo string) string {
	mode := "Solo"
	if len(config.Participants) == 2 {
		mode = "Pair"
	}
	profileName := "Saved profile"
	if profile, found := catalog.profile(config.ProfileID); found {
		profileName = profile.Name
	}
	var participants []string
	for _, participant := range config.Participants {
		participants = append(participants, wizardAgentLabel(participant.Agent))
	}
	text := fmt.Sprintf("%s · %s · %s · %s", mode, profileName, repo, strings.Join(participants, " → "))
	if !config.AgentFullAccess {
		text += " · restricted access"
	}
	if position := session.MessengerPosition(config.Messenger, config.MessengerScope); position.Enabled() {
		text += " · messenger: " + wizardMessengerLabel(position)
	}
	return text
}

func wizardAgentLabel(spec conversation.AgentSpec) string {
	label := agentName(spec)
	if agent, ok := agents.Lookup(spec.Kind); ok {
		if effort, ok := agent.Effort(spec.Effort); ok {
			label += " · " + effort.Label
		}
	}
	if spec.Kind == agents.Codex && spec.ServiceTier == conversation.ServiceTierFast {
		label += " · Fast"
	}
	return label
}

func (w *worker) wizardRecentControls(r *room, draft roomDraft, list wizardRecents) ([]string, []choice) {
	if len(list.rows) == 0 {
		return nil, nil
	}
	lines := []string{"Recent configurations", "Each is created as its line says, whatever the switches show."}
	var options []choice
	for i, recent := range list.rows {
		summary := recent.summary
		if parts := splitText(summary, wizardRecentSummaryLimit-1); len(parts) > 1 {
			summary = parts[0] + "…"
		}
		line := fmt.Sprintf("%d. %s", i+1, summary)
		if recent.unavailable != "" {
			lines = append(lines, line+" — "+recent.unavailable)
			continue
		}
		lines = append(lines, line)
		options = append(options, choice{fmt.Sprintf("Create %d", i+1), func(ctx context.Context, key string) {
			w.createWizardRoom(ctx, r, recent.config, key, func(ctx context.Context, refusal wizardRejection) {
				w.showWizardStart(ctx, r, draft, w.readWizardRecents(ctx), refusal.text())
			})
		}})
	}
	return lines, options
}
