package telegram

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func (f *chatFixture) wizardEditCount(text string) int {
	f.postsMu.Lock()
	defer f.postsMu.Unlock()
	count := 0
	for _, edit := range f.edits {
		if strings.Contains(edit.Text, text) {
			count++
		}
	}
	return count
}

func wizardKeyboardLabels(keyboard *inlineKeyboard) [][]string {
	rows := make([][]string, 0, len(keyboard.Buttons))
	for _, row := range keyboard.Buttons {
		var labels []string
		for _, button := range row {
			labels = append(labels, button.Text)
		}
		rows = append(rows, labels)
	}
	return rows
}

func setupWizardFixture(t *testing.T, w *worker) environment.Profile {
	t.Helper()
	platform := "linux/arm64"
	imageID := "sha256:" + strings.Repeat("a", 64)
	profile := environment.Profile{ID: "profile", Name: "Ready profile", Revision: 4, Ready: &environment.Resolution{
		Platform: platform, WorkspaceImage: imageID, LocalImage: artifact.LocalImage{EngineID: "engine", Platform: platform, ImageID: imageID},
		BuildContract: environment.LegacyWorkspaceBuildContract,
		Tools:         []environment.Tool{{ID: "codex"}, {ID: "claude"}},
	}}
	profile.Ready.WorkspaceBuildKey, profile.Ready.EnvironmentFingerprint, _ = profile.Ready.Identity()
	profile.PublishedDefinition = profile.Definition.PublicationDefinition()
	w.service.deps.Profiles = readyProfile{profile: profile}
	w.service.deps.Integrations = func(context.Context, string) (integrations.Status, error) {
		return integrations.Status{Codex: integrations.CodexConnectionStatus{CanLaunch: true}, Claude: integrations.ClaudeConnectionStatus{CanLaunch: true}}, nil
	}
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	w.service.deps.Credentials, err = credentials.NewService(&vaultRepository{}, cipher)
	if err != nil {
		t.Fatal(err)
	}
	w.config.BotToken = botToken
	w.config.Username = "testbot"
	config := w.config
	config.BoundUserID = testOwner
	if err := w.service.save(t.Context(), w.owner, config); err != nil {
		t.Fatal(err)
	}
	return profile
}

type wizardRepositories struct {
	unavailable bool
	listPage    int
}

func (s *wizardRepositories) Get(_ context.Context, _, id string) (repositories.Repository, error) {
	if s.unavailable {
		return repositories.Repository{}, repositories.ErrNotFound
	}
	return repositories.Repository{ID: id, PathWithNamespace: "team/project-" + id, Source: repositories.SourceGitLab}, nil
}

func (s *wizardRepositories) List(ctx context.Context, owner, _ string, page, _ int) (repositories.Page, error) {
	s.listPage = page
	repository, err := s.Get(ctx, owner, "200")
	return repositories.Page{Repositories: []repositories.Repository{repository}}, err
}

func (*wizardRepositories) RecentRepositories(context.Context, string, *session.RecentRepository, int) ([]session.RecentRepository, error) {
	return []session.RecentRepository{{RepositoryID: "1"}, {RepositoryID: "2"}, {RepositoryID: "3"}, {RepositoryID: "4"}, {RepositoryID: "5"}, {RepositoryID: "6"}}, nil
}

func TestTelegramWizardRecentAndRepositoryChoices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		profile := setupWizardFixture(t, w)
		repos := &wizardRepositories{}
		w.service.deps.Repositories, w.service.deps.RepositoryHistory = repos, repos
		config := conversation.Configuration{
			ProfileID: profile.ID, ProfileRevision: profile.Revision, RepositoryID: "1", Messenger: true,
			Participants: []conversation.ConfiguredParticipant{{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}}},
		}
		for position := 1; position <= conversation.RecentConfigurationLimit; position++ {
			saved := config
			saved.RepositoryID = strconv.Itoa(position)
			f.source.recent = append(f.source.recent, conversation.RecentConfiguration{Configuration: saved})
		}
		dm, r := chat{ID: testOwner, Type: "private"}, w.room(testOwner)
		w.processMessage(message{ID: 1, Chat: dm, From: &user{ID: testOwner}, Text: "new"})
		expected := [][]string{{"Create 1", "Create 2", "Create 3"}, {"✓ Solo", "Pair"}, {"✓ Off", "This project", "All"}, {"Next", "Refresh"}}
		f.postsMu.Lock()
		post := f.posted[len(f.posted)-1]
		f.postsMu.Unlock()
		rows := wizardKeyboardLabels(post.Keyboard)
		if !reflect.DeepEqual(rows, expected) {
			t.Fatalf("start layout = %v", rows)
		}
		for position := 1; position <= conversation.RecentConfigurationLimit; position++ {
			if strings.Contains(post.Text, "team/project-"+strconv.Itoa(position)) != (position <= 3) {
				t.Fatalf("recent configurations incorrectly rendered: %q", post.Text)
			}
		}
		t.Logf("Wizard message %d (sendMessage)\n%s\nButtons: %v", r.menu.messageID, post.Text, rows)
		press := func(label string) {
			t.Helper()
			for key, option := range r.menu.choices {
				if option.label == label {
					w.handleCallback(callbackQuery{ID: label, Data: key, From: user{ID: testOwner}, Message: &message{ID: r.menu.messageID, Date: 1, Chat: dm}})
					return
				}
			}
			t.Fatalf("missing %q", label)
		}
		repos.unavailable = true
		press("Create 1")
		if len(f.source.created) != 0 || !strings.Contains(r.wizard.text, "Repository unavailable") {
			t.Fatal("quick start from a stale control admitted a repository that lost access")
		}
		repos.unavailable = false
		press("Retry")
		press("Next")
		press("Ready profile")
		var recentCount int
		for _, button := range r.menu.choices {
			if strings.HasPrefix(button.label, "team/project-") {
				recentCount++
			}
		}
		if recentCount != 5 {
			t.Fatalf("recent repository choices = %d", recentCount)
		}
		press("More repositories")
		if repos.listPage != 1 {
			t.Fatal("More did not start the full repository list")
		}
		press("team/project-200 · GitLab")
		press("Codex · GPT-6.1 Sol")
		f.source.createErr = &session.CreateNotStartedError{Err: &session.SandboxLimitError{Limit: 32}}
		press("High")
		if len(f.source.created) != 1 || f.links.link != (Link{}) || !strings.Contains(r.wizard.text, "(the sandbox maximum of 32 is reached; delete a sandbox or raise the maximum in Settings → Resources)") || !strings.Contains(r.wizard.text, "Nothing was created") {
			t.Fatal("a proven pre-write failure did not offer a safe retry on the same step")
		}
		f.source.createErr = nil
		press("Retry")
		if len(f.source.created) != 2 || f.source.created[0].IdempotencyKey != f.source.created[1].IdempotencyKey ||
			f.source.created[1].RepositoryID != "200" || !f.source.created[1].AgentFullAccess {
			t.Fatalf("retry did not preserve the exact manual create: %+v", f.source.created)
		}
		<-r.output.Reader.Done
		r.output.Stop()
		f.links.link = Link{}
		if r.wizard != nil || r.menu != nil || r.wizardCard != nil || len(f.posted) != 1 ||
			f.wizardEditCount("This room is ready. New messages go to the Primary agent.") != 1 {
			t.Fatal("creation confirmation did not finish the wizard on its original message")
		}
		w.processMessage(message{ID: 2, Chat: dm, From: &user{ID: testOwner}, Text: "new"})
		press("Create 1")
		if len(f.source.created) != 3 {
			t.Fatalf("quick start attempts = %d", len(f.source.created))
		}
		recent := f.source.created[2]
		if recent.RepositoryID != "1" || recent.AgentFullAccess || !recent.Messenger || recent.ProfileRevision != config.ProfileRevision ||
			recent.Primary != config.Participants[0].Agent {
			t.Fatalf("recent configuration changed on create: %+v", recent)
		}
		<-r.output.Reader.Done
	})
}

func TestTelegramWizardStartsFreshAfterFailedReadyEditAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		f.source.current.SessionID = "sandbox"
		w := f.worker
		profile := setupWizardFixture(t, w)
		closer := &commandCloseFixture{}
		w.service.deps.CloseOps, w.service.deps.Closer = closer, closer
		f.editReply = func(_ string, edit editMessage) (*http.Response, error) {
			if strings.Contains(edit.Text, "is ready. New messages") {
				return botResponse(http.StatusServiceUnavailable, map[string]any{"ok": false, "error_code": 503})
			}
			return nil, nil
		}
		r := w.room(testOwner)
		m := telegramCommand(1, time.Now(), "/new")
		m.Chat = chat{ID: testOwner, Type: chatPrivate}
		<-dispatchRoomCommand(w, m)
		wizardID := r.menu.messageID
		config := conversation.Configuration{
			ProfileID: profile.ID, ProfileRevision: profile.Revision,
			Participants: []conversation.ConfiguredParticipant{{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}}},
		}
		r.mu.Lock()
		w.createWizardRoom(t.Context(), r, config, "create", func(_ context.Context, rejection wizardRejection) {
			t.Errorf("unexpected create refusal: %s", rejection.text())
		})
		r.mu.Unlock()
		if len(f.source.created) != 1 || f.links.link.ConversationID == "" ||
			f.wizardEditCount("is ready. New messages") != 1 {
			t.Fatal("the room did not link before the failed ready edit")
		}
		closer.state.Store(&terminal.CloseOperation{
			ID: "close", OwnerID: w.owner, SessionID: "sandbox", State: terminal.CloseKept,
		})
		m.ID, m.Text = 2, "/close"
		<-dispatchRoomCommand(w, m)
		if f.links.link != (Link{}) {
			t.Fatal("the close did not remove the linked room")
		}
		m.ID, m.Text = 3, "/new"
		<-dispatchRoomCommand(w, m)
		if r.menu == nil || r.menu.messageID == wizardID || r.wizard == nil ||
			!strings.Contains(r.wizard.text, "set the switches, then Next") {
			t.Fatal("/new did not open a fresh start view after close")
		}
	})
}

type wizardProfileCatalog []environment.Profile

func (p wizardProfileCatalog) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return p, nil
}

func TestTelegramPickerUsesThePublishedUnitRelease(t *testing.T) {
	for _, withLegacy := range []bool{false, true} {
		name := "unit only"
		if withLegacy {
			name = "different legacy release retained"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				f.links.link = Link{}
				w := f.worker
				profile := setupWizardFixture(t, w)
				base := profile.Ready.LocalImage
				verification := artifact.ToolUnitVerification{Base: base, Runtime: "fixture", Policy: "fixture"}
				unit := artifact.ToolUnit{QueueKey: strings.Repeat("b", 64), InstallKey: strings.Repeat("c", 64), EngineID: base.EngineID,
					AttemptID: "claude-attempt", Volume: "pandbox-fixture-claude", ManifestSHA256: strings.Repeat("d", 64),
					Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"claude"}}}
				unit.Verification = verification.Key(unit.InstallKey)
				release := &environment.Resolution{LocalImage: base, WorkspaceImage: base.ImageID, Platform: base.Platform,
					Tools: []environment.Tool{{ID: "claude"}}, Composition: &environment.ToolComposition{
						Definition: profile.Definition.PublicationDefinition(), Verification: verification, Keys: []string{unit.QueueKey}, Units: []artifact.ToolUnit{unit}}}
				var err error
				release.WorkspaceBuildKey, release.EnvironmentFingerprint, err = release.Identity()
				if err != nil {
					t.Fatal(err)
				}
				profile.UnitReady = release
				profile.Ready.Tools = []environment.Tool{{ID: "codex"}}
				profile.Ready.WorkspaceBuildKey, profile.Ready.EnvironmentFingerprint, err = profile.Ready.Identity()
				if err != nil {
					t.Fatal(err)
				}
				if !withLegacy {
					profile.Ready = nil
				}
				w.service.deps.Profiles = wizardProfileCatalog{profile}
				wizardCommand(w, testOwner, 1, "new")
				r := w.room(testOwner)
				for _, label := range []string{"Next", profile.Name, "No repository"} {
					wizardTap(t, w, r, label)
				}
				claude, _ := agents.Lookup(agents.Claude)
				codex, _ := agents.Lookup(agents.Codex)
				if !hasWizardButton(r, claude.Label+" · "+claude.Models[0].Label) ||
					hasWizardButton(r, codex.Label+" · "+codex.Models[0].Label) {
					t.Fatalf("wizard offered models from the wrong release: %s", r.wizard.text)
				}
			})
		})
	}
}

func TestTelegramWizardStartOverAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		f.links.link = Link{}
		profile := setupWizardFixture(t, w)
		noAgent := profile
		noAgent.ID, noAgent.Name = "unavailable", "Profile without a ready agent"
		unavailableImage := *profile.Ready
		unavailableImage.Tools = []environment.Tool{{ID: "claude"}}
		unavailableImage.WorkspaceBuildKey, unavailableImage.EnvironmentFingerprint, _ = unavailableImage.Identity()
		noAgent.Ready = &unavailableImage
		w.service.deps.Profiles = wizardProfileCatalog{profile, noAgent}
		availabilityUnknown := true
		w.service.deps.Integrations = func(context.Context, string) (integrations.Status, error) {
			if availabilityUnknown {
				return integrations.Status{}, errors.New("availability check timed out")
			}
			return integrations.Status{Codex: integrations.CodexConnectionStatus{CanLaunch: true}}, nil
		}

		dm, r := chat{ID: testOwner, Type: chatPrivate}, w.room(testOwner)
		newRoom := func() { w.processMessage(message{ID: 1, Chat: dm, From: &user{ID: testOwner}, Text: "new"}) }
		has := func(label string) bool {
			for _, option := range r.menu.choices {
				if option.label == label {
					return true
				}
			}
			return false
		}
		press := func(label string) {
			t.Helper()
			for key, option := range r.menu.choices {
				if option.label == label {
					w.handleCallback(callbackQuery{ID: label, Data: key, From: user{ID: testOwner}, Message: &message{ID: r.menu.messageID, Date: 1, Chat: dm}})
					return
				}
			}
			t.Fatalf("missing %q", label)
		}

		newRoom()
		press("Next")
		if !has("Ready profile") || !has(noAgent.Name) {
			t.Fatal("the profile picker dropped a prepared profile before model availability was checked")
		}
		press(noAgent.Name)
		press("No repository")
		if !has("Retry") {
			t.Fatal("unknown integration availability did not offer a retry in the model picker")
		}
		availabilityUnknown = false
		press("Retry")
		if has("Claude · Sonnet") || !strings.Contains(r.wizard.text, "No agent in this profile is connected and ready to launch.") {
			t.Fatal("a disconnected integration was not refused at model selection")
		}
		steps := []string{"Next", "Ready profile", "No repository", "Codex · GPT-6.1 Sol"}
		press("Start over")
		for count := 1; count <= len(steps); count++ {
			for _, label := range steps[:count] {
				press(label)
			}
			press("Start over")
			if !has("Next") || len(f.source.created) != 0 {
				t.Fatalf("start over did not return from step %d", count)
			}
		}

		f.source.createErr = &session.CreateNotStartedError{Err: errors.New("admission request refused before creating")}
		for _, label := range steps {
			press(label)
		}
		press("High")
		notice := r.wizard.text
		press("Retry")
		if r.wizard.text != notice || len(f.source.created) != 2 ||
			f.source.created[0].IdempotencyKey != f.source.created[1].IdempotencyKey {
			t.Fatal("retry grew the notice or used a new idempotency key")
		}
		press("Start over")
		for _, label := range steps {
			press(label)
		}
		f.source.createErr = conversation.ErrUnconfirmed
		press("High")
		newRoom()
		if len(f.source.created) != 3 || r.menu != nil || f.wizardEditCount("New stays blocked in this chat") != 1 || r.wizardBlocked == "" {
			t.Fatal("a fresh New bypassed an unresolved create")
		}
	})
}

func TestTelegramWizardAcknowledgesTapAndEditsTheActiveMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.links.link = Link{}
		w := f.worker
		setupWizardFixture(t, w)
		group, room := chat{ID: testGroup, Type: chatSupergroup}, w.room(testGroup)
		w.openWizard(t.Context(), room)
		start := room.menu
		var nextToken string
		for token, action := range start.choices {
			if action.label == "Next" {
				nextToken = token
			}
		}
		if nextToken == "" {
			t.Fatal("missing Next button")
		}
		acknowledged := make(chan struct{})
		var staleFeedback string
		f.tapReply = func(id, text string) {
			if id == "valid" && text == "" {
				close(acknowledged)
			}
			if id == "stale" {
				staleFeedback = text
			}
		}
		f.ownerProbe = func() (*http.Response, error) {
			select {
			case <-acknowledged:
			case <-time.After(time.Second):
				t.Fatal("the callback was not acknowledged before the membership check completed")
			}
			return nil, nil
		}
		f.editReply = func(method string, request editMessage) (*http.Response, error) {
			if request.Text == "Loading…" {
				if method != "editMessageText" || request.Keyboard == nil || len(request.Keyboard.Buttons) != 1 ||
					len(request.Keyboard.Buttons[0]) != 1 || request.Keyboard.Buttons[0][0].Disabled == nil ||
					request.Keyboard.Buttons[0][0].Data != "" {
					t.Fatalf("Loading left the keyboard enabled: %+v", request)
				}
			}
			return nil, nil
		}
		tap := callbackQuery{ID: "valid", Data: nextToken, From: user{ID: testOwner},
			Message: &message{ID: start.messageID, Date: 1, Chat: group}}
		w.handleCallback(tap)
		presented := room.menu
		tap.ID = "stale"
		w.handleCallback(tap)
		if len(f.posted) != 1 || len(f.edits) != 2 || room.menu != presented || staleFeedback == "" {
			t.Fatalf("expected one post and two edits; posts=%d edits=%d stale feedback=%q", len(f.posted), len(f.edits), staleFeedback)
		}
		for _, edit := range f.edits {
			if edit.ChatID != group.ID || edit.MessageID != start.messageID {
				t.Fatalf("edit moved to another message: %+v", edit)
			}
		}
		if !strings.Contains(f.edits[1].Text, "Choose a ready profile:") {
			t.Fatalf("unexpected next step %q", f.edits[1].Text)
		}
		t.Logf("Wizard message %d pending (editMessageText)\n%s\nButtons: %v (disabled)", start.messageID, f.edits[0].Text, wizardKeyboardLabels(f.edits[0].Keyboard))
		t.Logf("Wizard message %d next step (editMessageText)\n%s\nButtons: %v", start.messageID, f.edits[1].Text, wizardKeyboardLabels(f.edits[1].Keyboard))

		w.openWizard(t.Context(), room)
		last := len(f.edits) - 1
		if len(f.posted) != 1 || f.editMethods[last] != "editMessageReplyMarkup" ||
			f.edits[last].MessageID != start.messageID || f.edits[last].Text != "" {
			t.Fatal("reopening the unchanged view did not refresh the keyboard in place")
		}
	})
}

func TestTelegramWizardReplacesOnlyAConfirmedUnavailableTarget(t *testing.T) {
	for _, tc := range []struct {
		name, description string
		ambiguous         bool
		replace           bool
		plainNewBody      bool
	}{
		{name: "deleted during a markup edit", description: "Bad Request: message to edit not found", replace: true},
		{name: "explicit expiry during a text edit", description: "Bad Request: MESSAGE_EDIT_TIME_EXPIRED", replace: true, plainNewBody: true},
		{name: "unexplained inability to edit", description: "Bad Request: message can't be edited"},
		{name: "rejected markup", description: "Bad Request: BUTTON_DATA_INVALID"},
		{name: "rejected text", description: "Bad Request: message is too long", plainNewBody: true},
		{name: "timeout keeps the target", ambiguous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				f.links.link = Link{}
				w := f.worker
				setupWizardFixture(t, w)
				room := w.room(testOwner)
				w.openWizard(t.Context(), room)
				id := room.menu.messageID
				text := room.wizard.text
				if tc.plainNewBody {
					text = "Choose a profile"
				}
				f.editReply = func(_ string, _ editMessage) (*http.Response, error) {
					if tc.ambiguous {
						return nil, context.DeadlineExceeded
					}
					return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": tc.description})
				}
				w.presentWizard(t.Context(), room, wizardView{text: text, rows: room.wizard.rows})
				if tc.replace {
					if len(f.posted) != 2 || room.menu == nil || room.menu.messageID == id {
						t.Fatalf("confirmed loss failed to replace the wizard exactly once: posts=%d menu=%+v", len(f.posted), room.menu)
					}
					return
				}
				if len(f.posted) != 1 || room.wizardCard.id != id || room.menu != nil {
					t.Fatalf("an unconfirmed or rejected edit replaced the wizard: posts=%d card=%+v menu=%+v", len(f.posted), room.wizardCard, room.menu)
				}
				f.editReply = nil
				w.openWizard(t.Context(), room)
				if len(f.posted) != 1 || room.menu == nil || room.menu.messageID != id {
					t.Fatal("recovery did not reuse the original message")
				}
				if tc.ambiguous && f.editMethods[len(f.editMethods)-1] != "editMessageText" {
					t.Fatal("recovery used a keyboard-only edit even though the earlier text was unconfirmed")
				}
			})
		})
	}
}

func TestTelegramWizardRecentsKeepUnavailableRowsAndNumbering(t *testing.T) {
	list := wizardRecents{rows: []wizardRecent{
		{summary: strings.Repeat("🚀", textLimit)},
		{summary: "Archived project", unavailable: "Repository unavailable"},
		{summary: "Release tools"},
	}}
	w := &worker{}
	lines, choices := w.wizardRecentControls(&room{}, roomDraft{}, list)
	text := strings.Join(lines, "\n")
	if textWidth(text) >= textLimit || !strings.Contains(text, "2. Archived project — Repository unavailable\n3. Release tools") {
		t.Fatalf("unavailable row or third recent was lost: %q", text)
	}
	if len(choices) != 2 || choices[0].label != "Create 1" || choices[1].label != "Create 3" {
		t.Fatalf("unavailable configuration changed the numbering: %+v", choices)
	}
}

func TestTelegramWizardRechecksLinkAfterShowingLoading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		link := f.links.link
		link.ChatID = testOwner
		f.links.link = Link{}
		w, r := f.worker, f.worker.room(testOwner)
		called := false
		w.presentWizard(t.Context(), r, wizardView{text: "Choose a step", rows: [][]choice{{{
			"Next", func(context.Context, string) { called = true },
		}}}})
		id := r.menu.messageID
		f.editReply = func(_ string, edit editMessage) (*http.Response, error) {
			if edit.Text == "Loading…" {
				f.links.link = link
			}
			return nil, nil
		}
		for token := range r.menu.choices {
			w.handleCallback(callbackQuery{ID: "tap", Data: token, From: user{ID: testOwner},
				Message: &message{ID: id, Date: 1, Chat: chat{ID: testOwner, Type: chatPrivate}}})
		}
		if called || len(f.posted) != 1 || r.menu != nil {
			t.Fatal("the loading edit allowed an unlinked wizard action after a new link was installed")
		}
	})
}
