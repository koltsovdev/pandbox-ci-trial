package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

func wizardTap(t *testing.T, w *worker, r *room, label string) {
	t.Helper()
	tap := callbackFor(t, r, label)
	if r.id == w.bound.Load() {
		tap.Message.Chat.Type = chatPrivate
	}
	w.handleCallback(tap)
}

func wizardCommand(w *worker, chatID, id int64, text string) {
	m := telegramCommand(id, time.Now(), text)
	m.Chat.ID = chatID
	if chatID == w.bound.Load() {
		m.Chat.Type = chatPrivate
	}
	<-dispatchRoomCommand(w, m)
}

func requireWizardText(t *testing.T, r *room, texts ...string) {
	t.Helper()
	if r.wizard == nil {
		t.Fatal("wizard is missing")
	}
	for _, text := range texts {
		if !strings.Contains(r.wizard.text, text) {
			t.Fatalf("missing %q in the wizard:\n%s", text, r.wizard.text)
		}
	}
}

func hasWizardButton(r *room, label string) bool {
	if r.menu == nil {
		return false
	}
	for _, choice := range r.menu.choices {
		if choice.label == label {
			return true
		}
	}
	return false
}

func TestTelegramWizardUnlinkedGroupIsSilentAndPrivateHintAppearsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		setupWizardFixture(t, w)
		wizardCommand(w, testGroup, 1, "this is an ordinary post")
		wizardCommand(w, testGroup, 2, "/status")
		wizardCommand(w, testOwner, 3, "/start")
		wizardCommand(w, testOwner, 4, "another post")
		wizardCommand(w, testOwner, 5, "/start")
		if f.count("", testGroup) != 0 || f.count("Send /new", testOwner) != 1 || len(f.posted) != 1 ||
			f.posted[0].Keyboard != nil || len(f.source.inputs) != 0 {
			t.Fatalf("unexpected unlinked-room messages: %+v, inputs=%+v", f.posted, f.source.inputs)
		}
		wizardCommand(w, testGroup, 5, "/new")
		if f.count("set the switches, then Next.", testGroup) != 1 {
			t.Fatal("explicit /new did not open the group wizard")
		}
	})
}

func TestTelegramWizardStartExplainsChoicesAndUsesNativeStyle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		setupWizardFixture(t, w)
		wizardCommand(w, testOwner, 1, "/new")
		r := w.room(testOwner)
		requireWizardText(t, r, "Agents", "read-only peer that reviews and argues", "Messenger",
			"set the switches, then Next.")
		if strings.Contains(r.wizard.text, "Recent configurations") {
			t.Fatal("an empty Recent section took up space")
		}
		selected := map[string]bool{}
		for _, row := range f.posted[0].Keyboard.Buttons {
			for _, b := range row {
				if b.Style == "primary" {
					selected[b.Text] = true
				}
			}
		}
		if len(selected) != 2 || !selected["✓ Solo"] || !selected["✓ Off"] {
			t.Fatalf("selected controls = %v", selected)
		}
		wizardTap(t, w, r, "Pair")
		wizardTap(t, w, r, "This project")
		requireWizardText(t, r, "same repository")
		wizardTap(t, w, r, "All")
		requireWizardText(t, r, "Partner is on", wizardMessengerDescription(session.MessengerAll))
		t.Logf("Pair start:\n%s", r.wizard.text)
	})
}

type wizardRecentFeed struct {
	*outputSource
	current atomic.Pointer[[]conversation.RecentConfiguration]
}

func (s *wizardRecentFeed) RecentConfigurations(context.Context, string) ([]conversation.RecentConfiguration, error) {
	if rows := s.current.Load(); rows != nil {
		return *rows, nil
	}
	return nil, nil
}

type countedWizardRepositories struct {
	wizardRepositories
	gets atomic.Int32
}

func (s *countedWizardRepositories) Get(ctx context.Context, owner, id string) (repositories.Repository, error) {
	s.gets.Add(1)
	return s.wizardRepositories.Get(ctx, owner, id)
}

func TestTelegramIdleNewWizardMakesNoRepositoryReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		profile := setupWizardFixture(t, w)
		repositories := &countedWizardRepositories{}
		w.service.deps.Repositories = repositories
		feed := &wizardRecentFeed{outputSource: f.source}
		entries := []conversation.RecentConfiguration{{Configuration: conversation.Configuration{
			ProfileID: profile.ID, ProfileRevision: profile.Revision, RepositoryID: "123", AgentFullAccess: true,
			Participants: []conversation.ConfiguredParticipant{{Role: conversation.Primary, Agent: conversation.AgentSpec{
				Kind: "codex", Model: "gpt-6.1-sol", Effort: "high",
			}}},
		}}}
		feed.current.Store(&entries)
		w.service.deps.Conversations = feed
		wizardCommand(w, testOwner, 1, "new")
		r := w.room(testOwner)
		requireWizardText(t, r, "team/project-123")
		if got := repositories.gets.Load(); got != 1 {
			t.Fatalf("opening the wizard made %d repository reads", got)
		}
		time.Sleep(3*wizardRefreshInterval + time.Millisecond)
		synctest.Wait()
		if got := repositories.gets.Load(); got != 1 || r.wizardCard.stopObserving != nil {
			t.Fatalf("idle wizard made %d total repository reads", got)
		}
		wizardTap(t, w, r, "Refresh")
		if got := repositories.gets.Load(); got != 2 {
			t.Fatalf("explicit Refresh made %d total repository reads", got)
		}
	})
}

func TestTelegramProfileObserverEditsOnlyOnChangeHonorsRateLimitAndStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		profile := setupWizardFixture(t, w)
		feed := &wizardProfileFeed{}
		update := func(name string) {
			profile.Name = name
			feed.current.Store(&wizardProfileFeedResult{profiles: []environment.Profile{profile}})
		}
		update(profile.Name)
		w.service.deps.Profiles = feed
		wizardCommand(w, testOwner, 1, "new")
		r := w.room(testOwner)
		wizardTap(t, w, r, "Next")
		synctest.Wait()
		initialEdits := len(f.edits)
		var attempts []time.Time
		var failTarget atomic.Bool
		f.editReply = func(_ string, _ editMessage) (*http.Response, error) {
			attempts = append(attempts, time.Now())
			if len(attempts) == 1 {
				return botResponse(http.StatusTooManyRequests, map[string]any{
					"ok": false, "error_code": 429, "parameters": map[string]int{"retry_after": 12},
				})
			}
			if failTarget.Load() {
				return botRefusal(http.StatusBadRequest, http.StatusBadRequest, "Bad Request: message to edit not found")
			}
			return nil, nil
		}
		attemptTimes := func() []time.Time {
			r.mu.Lock()
			defer r.mu.Unlock()
			return slices.Clone(attempts)
		}
		first := r.menu
		time.Sleep(wizardRefreshInterval + time.Millisecond)
		synctest.Wait()
		if len(f.edits) != initialEdits || r.menu != first {
			t.Fatal("the observer changed an unchanged profile card or invalidated its buttons")
		}
		update("Updated profile")
		time.Sleep(3 * wizardRefreshInterval)
		synctest.Wait()
		if got := attemptTimes(); len(got) != 1 || len(f.posted) != 1 {
			t.Fatalf("the observer ignored Retry-After or created a new post: %v, %d posts", got, len(f.posted))
		}
		time.Sleep(wizardRefreshInterval)
		synctest.Wait()
		if got := attemptTimes(); len(got) != 2 || got[1].Sub(got[0]) < 12*time.Second ||
			f.edits[len(f.edits)-1].MessageID != first.messageID || !hasWizardButton(r, "Updated profile") {
			t.Fatalf("retry failed to update the existing profile card: attempts=%v edits=%+v", got, f.edits)
		}
		failTarget.Store(true)
		update("Unavailable post")
		time.Sleep(3 * wizardRefreshInterval)
		synctest.Wait()
		if got := attemptTimes(); len(got) != 3 || len(f.posted) != 1 || r.wizardCard.stopObserving != nil || !r.wizardCard.observerFailed {
			t.Fatalf("definite refusal did not stop the observer: attempts=%v posts=%+v card=%+v", got, f.posted, r.wizardCard)
		}
	})
}

func TestTelegramProfileObservationExpiresUntilInteraction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		profile := setupWizardFixture(t, w)
		feed := &wizardProfileFeed{}
		feed.current.Store(&wizardProfileFeedResult{profiles: []environment.Profile{profile}})
		w.service.deps.Profiles = feed
		wizardCommand(w, testOwner, 1, "new")
		r := w.room(testOwner)
		wizardTap(t, w, r, "Next")
		time.Sleep(wizardIdleTimeout + time.Millisecond)
		profile.Name = "Updated after idle"
		feed.current.Store(&wizardProfileFeedResult{profiles: []environment.Profile{profile}})
		time.Sleep(2 * wizardRefreshInterval)
		synctest.Wait()
		if hasWizardButton(r, profile.Name) {
			t.Fatal("expired observer updated the card")
		}
		wizardTap(t, w, r, "Refresh")
		if !hasWizardButton(r, profile.Name) {
			t.Fatal("explicit Refresh did not renew the profile view")
		}
	})
}

type wizardProfileFeed struct {
	current atomic.Pointer[wizardProfileFeedResult]
}

type wizardProfileFeedResult struct {
	profiles []environment.Profile
	err      error
}

func (s *wizardProfileFeed) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	current := s.current.Load()
	return current.profiles, current.err
}

func TestTelegramWizardProfilesKeepPagedReadyListOnTransientFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		seed := setupWizardFixture(t, w)
		w.service.deps.Integrations = func(context.Context, string) (integrations.Status, error) {
			return integrations.Status{}, context.DeadlineExceeded
		}
		var entries []environment.Profile
		for i := range 9 {
			profile := seed
			profile.ID, profile.Name = fmt.Sprintf("profile-%d", i), fmt.Sprintf("Ready %d", i+1)
			entries = append(entries, profile)
		}
		retry := time.Now().Add(time.Minute)
		unprepared := environment.Profile{ID: "draft", Name: "Still being prepared",
			Preparation: &environment.Preparation{State: "retrying", Reason: "Builder is busy", NextAttemptAt: &retry}}
		entries = append(entries, unprepared)
		profiles := &wizardProfileFeed{}
		profiles.current.Store(&wizardProfileFeedResult{profiles: entries})
		w.service.deps.Profiles = profiles
		wizardCommand(w, testOwner, 1, "new")
		r := w.room(testOwner)
		wizardTap(t, w, r, "Next")
		if !hasWizardButton(r, "Ready 8") || hasWizardButton(r, "Ready 9") || hasWizardButton(r, unprepared.Name) {
			t.Fatal("the first page did not preserve ready-only pagination by eight")
		}
		wizardTap(t, w, r, "Next page")
		id := r.menu.messageID
		profiles.current.Store(&wizardProfileFeedResult{err: context.DeadlineExceeded})
		time.Sleep(wizardRefreshInterval + time.Millisecond)
		synctest.Wait()
		requireWizardText(t, r, unprepared.Name+":", "Builder is busy", "Next attempt: "+retry.UTC().Format("15:04:05 UTC"), "Profiles are unavailable: request timed out.")
		if !hasWizardButton(r, "Ready 9") || !hasWizardButton(r, "Retry") || len(f.posted) != 1 || r.menu.messageID != id {
			t.Fatal("the transient failure cleared the current page or posted a new card")
		}
		t.Logf("Profiles with a stalled catalog:\n%s", r.wizard.text)
	})
}

type wizardRepoOutage struct {
	*wizardRepositories
	err error
}

func (s *wizardRepoOutage) List(ctx context.Context, owner, query string, page, limit int) (repositories.Page, error) {
	if s.err != nil {
		return repositories.Page{}, s.err
	}
	return s.wizardRepositories.List(ctx, owner, query, page, limit)
}

func TestTelegramWizardRepositoryKeepsPageAndNoRepositoryOnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		setupWizardFixture(t, w)
		repos := &wizardRepoOutage{wizardRepositories: &wizardRepositories{}, err: context.DeadlineExceeded}
		w.service.deps.Repositories, w.service.deps.RepositoryHistory = repos, repos
		wizardCommand(w, testOwner, 1, "/new")
		r := w.room(testOwner)
		for _, label := range []string{"This project", "Next", "Ready profile", "More repositories"} {
			wizardTap(t, w, r, label)
		}
		requireWizardText(t, r, "Repositories are unavailable: request timed out.", "Showing the last available page.")
		if !hasWizardButton(r, "team/project-1 · GitLab") || !hasWizardButton(r, "Retry") || !hasWizardButton(r, "No repository") {
			t.Fatal("repository timeout discarded the last available page")
		}
		t.Logf("Repository timeout:\n%s", r.wizard.text)
		wizardTap(t, w, r, "No repository")
		requireWizardText(t, r, "Choose the model of the agent:")
	})
}

func TestTelegramWizardStaleMessengerShowsObservedModeThroughSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		setupWizardFixture(t, w)
		wizardCommand(w, testOwner, 1, "/new")
		wizardCommand(w, testGroup, 2, "/new")
		private, group := w.room(testOwner), w.room(testGroup)
		wizardTap(t, w, group, "All")
		wizardTap(t, w, private, "This project")
		requireWizardText(t, private, "You changed Messenger in another wizard. It is All now. Press again to change it.", wizardMessengerDescription(session.MessengerAll))
		t.Logf("Stale Messenger press:\n%s", private.wizard.text)
		for _, label := range []string{"Next", "Ready profile", "No repository", "Codex · GPT-6.1 Sol"} {
			wizardTap(t, w, private, label)
			requireWizardText(t, private, "Messenger: All")
		}
	})
}

func TestTelegramWizardCreateShowsSummaryAndReturnsTypedRefusalToPicker(t *testing.T) {
	for _, scenario := range []struct {
		name string
		err  error
		want string
	}{
		{"repository", repositories.ErrRejected, "Choose a repository:"},
		{"model", &session.UnsupportedSelectionError{Kind: "codex", Field: "model", Value: "gpt-6.1-sol"}, "Choose the model of the agent:"},
		{"effort", &session.UnsupportedSelectionError{Kind: "codex", Field: "effort", Value: "high"}, "Choose reasoning effort:"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				f.links.link = Link{}
				w := f.worker
				setupWizardFixture(t, w)
				repos := &wizardRepositories{}
				w.service.deps.Repositories, w.service.deps.RepositoryHistory = repos, repos
				wizardCommand(w, testOwner, 1, "new")
				r := w.room(testOwner)
				id := r.menu.messageID
				f.source.createErr = scenario.err
				for _, label := range []string{"Next", "Ready profile", "team/project-1 · GitLab", "Codex · GPT-6.1 Sol", "High"} {
					wizardTap(t, w, r, label)
				}
				requireWizardText(t, r, "That configuration is no longer available:", scenario.want)
				if len(f.posted) != 1 || f.wizardEditCount("Creating the conversation: Solo · Ready profile · team/project-1 · GitLab") != 1 ||
					len(f.source.created) != 1 || id != r.menu.messageID {
					t.Fatal("create progress or refusal did not edit the current message")
				}
				t.Logf("Typed create refusal:\n%s", r.wizard.text)
			})
		})
	}
}

func TestTelegramWizardPeerPromptKeepsPrimaryOnCatalogFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		setupWizardFixture(t, w)
		wizardCommand(w, testOwner, 1, "/new")
		r := w.room(testOwner)
		for _, label := range []string{"Pair", "Next", "Ready profile", "No repository", "Codex · GPT-6.1 Sol"} {
			wizardTap(t, w, r, label)
		}
		w.service.deps.Integrations = func(context.Context, string) (integrations.Status, error) {
			return integrations.Status{}, errors.New("availability temporarily unknown")
		}
		wizardTap(t, w, r, "High")
		requireWizardText(t, r, "Primary: Codex · GPT-6.1 Sol · High", "Choose the model of the peer (read-only):",
			"\nPandbox could not check agent availability.")
		if !hasWizardButton(r, "Retry") || hasWizardButton(r, "Codex · GPT-6.1 Sol") {
			t.Fatal("unknown eligibility offered an agent")
		}
		t.Logf("Peer model prompt after failed availability check:\n%s", r.wizard.text)
	})
}

func TestTelegramWizardPendingFallsBackOnOlderInlineKeyboards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		setupWizardFixture(t, w)
		var rejected, cleared int
		f.editReply = func(_ string, edit editMessage) (*http.Response, error) {
			if edit.Text == "Loading…" && edit.Keyboard != nil && len(edit.Keyboard.Buttons) == 1 &&
				edit.Keyboard.Buttons[0][0].Disabled != nil {
				rejected++
				return botRefusal(400, 400, "Bad Request: Text buttons are not allowed in the inline keyboard")
			}
			if edit.Text == "Loading…" && edit.Keyboard != nil && len(edit.Keyboard.Buttons) == 0 {
				cleared++
			}
			return nil, nil
		}
		wizardCommand(w, testOwner, 1, "new")
		r := w.room(testOwner)
		id := r.wizardCard.id
		wizardTap(t, w, r, "Next")
		requireWizardText(t, r, "Choose a ready profile:")
		if rejected != 1 || cleared != 1 || r.wizardCard.id != id || len(f.posted) != 1 {
			t.Fatal("older Bot API did not move from a disabled button to an empty keyboard on the same card")
		}
		t.Logf("Older Bot API pending: Loading… with an empty keyboard, then %s", r.wizard.text)
	})
}

func TestTelegramWizardWaitsForConfirmationOfTheSameCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		link := f.links.link
		f.links.link = Link{}
		w := f.worker
		r := w.room(testGroup)
		setupWizardFixture(t, w)
		wizardCommand(w, testGroup, 1, "/new")
		id := r.wizardCard.id
		r.mu.Lock()
		w.blockWizard(w.ctx, r, link.ConversationID, "Pandbox could not confirm creation. "+wizardWebCheck("himalia"))
		r.mu.Unlock()
		wizardCommand(w, testGroup, 2, "/new")
		requireWizardText(t, r, "workspace’s Sessions list", "himalia", "New stays blocked")
		t.Logf("Unconfirmed creation:\n%s", r.wizard.text)
		if r.menu != nil || len(f.source.created) != 0 || len(f.posted) != 1 || r.wizardCard.id != id {
			t.Fatal("reopening an unconfirmed create issued a new request")
		}
		f.links.link = link
		wizardCommand(w, testGroup, 3, "/new")
		if r.wizardBlocked != "" || r.wizardCard != nil || len(f.source.created) != 0 ||
			f.wizardEditCount("This conversation has ended. Send /disconnect before starting a new one.") != 1 {
			t.Fatal("a confirmed exact link did not resolve the blocked wizard")
		}
	})
}
