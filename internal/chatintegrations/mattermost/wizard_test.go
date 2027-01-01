package mattermost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestReadyNoticeIncludesCommandsInTheSameMessage(t *testing.T) {
	participants := []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"}},
	}
	for _, tc := range []struct {
		name, heading, task string
		count               int
	}{
		{"solo", "Ready: Claude.", "Write a message to give it a task.", 1},
		{"pair", "Pair is ready: Claude and Codex.", "Write a message to give the primary agent a task. Reply in a thread of Codex to talk to the peer directly.", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room := conversation.Conversation{Participants: participants[:tc.count]}
			message := creationNotice(room, string(conversation.StatusActive), "sandbox_ready")
			lines := strings.Split(message, "\n")
			if len(lines) != 11 || lines[0] != tc.heading || lines[1] != tc.task || lines[2] != "" ||
				lines[10] != "Send `close` as a new top-level message in the channel to apply the Sandbox close policy." {
				t.Fatalf("ready announcement = %q", message)
			}
			for index, command := range []string{"status", "cancel", "close", "model", "messenger", "recap"} {
				prefix := "- `" + command + "` "
				if description, ok := strings.CutPrefix(lines[index+3], prefix); !ok || description == "" {
					t.Fatalf("missing command and description: %q", lines[index+3])
				}
			}
		})
	}
}

func TestManualWizardCreatesOnTheLastEffort(t *testing.T) {
	for _, test := range []struct {
		name  string
		pair  bool
		steps []string
	}{
		{"solo in five clicks", false, []string{"Next", "Private profile", "private/repository · GitLab", "Codex · GPT-6.1 Sol", "Low"}},
		{"pair in eight clicks", true, []string{"Pair", "Next", "Private profile", "private/repository · GitLab", "Codex · GPT-6.1 Sol", "Low", "Claude · Opus 5.5", "High"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			f.configs = nil
			w.onPost(r, post{ID: "other-new", ChannelID: r.id, UserID: "another-member", Message: "new"})
			if len(f.currentCard().Actions) != 0 {
				t.Fatal("another member opened the wizard")
			}
			openRoomWizard(t, w, r)
			start := roomButton(t, w, r, test.steps[0])
			for i, label := range test.steps[:len(test.steps)-1] {
				if pending := pressRoomButton(t, w, r, label); pending.Update == nil {
					t.Fatalf("step %q did not return a pending update", label)
				}
				if len(f.creates) != 0 {
					t.Fatalf("created a room at step %d", i+1)
				}
				if i == 0 {
					if stale, err := w.service.Action(start); err != nil || !strings.Contains(stale.EphemeralText, "expired") {
						t.Fatalf("previous step remained active: %+v, %v", stale, err)
					}
				}
				if test.pair && label == "Low" {
					card := f.currentCard().Text
					if !strings.Contains(card, "Primary: **Codex GPT-6.1 Sol · Low**") || !strings.Contains(card, "Choose the model of the peer (read-only):") {
						t.Fatalf("unexpected peer model step: %q", card)
					}
				}
			}
			last := test.steps[len(test.steps)-1]
			finish := roomButton(t, w, r, last)
			if pending := pressRoomButton(t, w, r, last); pending.Update == nil {
				t.Fatalf("last step %q did not return a pending update", last)
			}
			if stale, err := w.service.Action(finish); err != nil || !strings.Contains(stale.EphemeralText, "expired") {
				t.Fatalf("duplicate last effort remained active: %+v, %v", stale, err)
			}
			if len(f.creates) != 1 {
				t.Fatalf("creates = %+v", f.creates)
			}
			request := f.creates[0]
			if request.IdempotencyKey != w.key("create", finish.Context.Action) || request.RepositoryID != "123" || request.ReleaseID != "" ||
				(request.Peer != nil) != test.pair || request.AgentFullAccess != wizardFullAccess {
				t.Fatalf("unexpected create: %+v", request)
			}
			creating := f.currentCard()
			if !strings.HasPrefix(creating.Text, "Creating the ") || len(creating.Actions) != 0 || r.postID != "" {
				t.Fatalf("unexpected creating controls: %+v", creating)
			}
			if r.interaction != nil {
				t.Fatal("creation left a room control post")
			}
		})
	}
}

func TestNewPostsLoadingBeforeReadingRecentCatalog(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	entered := make(chan struct{}, 1)
	load := make(chan struct{})
	release := sync.OnceFunc(func() { close(load) })
	defer release()
	f.profileRead = func(ctx context.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-load:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.onPost(r, post{ID: "start-new", ChannelID: r.id, UserID: w.boundUser(), Message: "new"})
	}()
	waitWizardTest(t, entered)
	if card := f.currentCard(); card.Text != actionLoadingText || len(card.Actions) != 0 || len(f.messages()) != 1 {
		t.Fatalf("catalog read started before the Loading post: %+v, posts %v", card, f.messages())
	}
	release()
	waitWizardTest(t, done)
	roomButton(t, w, r, "Next")
	if r.postID != "controls-1" || len(f.messages()) != 1 || strings.Contains(f.currentCard().Text, actionLoadingText) {
		t.Fatalf("start view did not replace Loading on the original post: %q, %+v", r.postID, f.currentCard())
	}
}

func TestWizardActionWaitsForTheInlineUpdateAndClearsLoading(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		final  string
		button string
	}{
		{name: "success", final: "Choose a ready profile:", button: "Private profile"},
		{name: "failure", err: errors.New("catalog unavailable"), final: "Profiles are unavailable:", button: "Retry"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			f.configs = nil
			f.pendingReads = make(chan string, 2)
			entered := make(chan struct{}, 1)
			load := make(chan struct{})
			release := sync.OnceFunc(func() { close(load) })
			defer release()
			f.profileRead = func(ctx context.Context) error {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-load:
					return test.err
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			openRoomWizard(t, w, r)
			action := roomButton(t, w, r, "Next")
			f.mu.Lock()
			f.pending = map[string]string{action.PostID: "earlier-version"}
			f.mu.Unlock()
			response, err := w.service.Action(action)
			if err != nil || response.EphemeralText != "" {
				t.Fatalf("Next was rejected: %+v, %v", response, err)
			}
			checkPendingActionUpdate(t, response, action, "Next", controlPostText)
			if observed := waitWizardTest(t, f.pendingReads); observed != "earlier-version" {
				t.Fatalf("Mattermost did not see the previous version: %q", observed)
			}
			select {
			case <-entered:
				t.Fatal("work started before Mattermost committed the callback update")
			default:
			}
			f.applyActionUpdate(action.PostID, response.Update)
			waitWizardTest(t, entered)
			if card := f.currentCard(); !strings.Contains(card.Text, actionLoadingText) {
				t.Fatalf("slow step overwrote the pending card: %+v", card)
			}
			if duplicate, err := w.service.Action(action); err != nil || duplicate.Update != nil || !strings.Contains(duplicate.EphemeralText, "processing") {
				t.Fatalf("duplicate returned %+v, %v", duplicate, err)
			}
			release()
			roomButton(t, w, r, test.button)
			if card := f.currentCard(); strings.Contains(card.Text, actionLoadingText) || !strings.Contains(card.Text, test.final) || action.PostID != r.postID {
				t.Fatalf("final state did not replace Loading on the same card: %+v, post=%q", card, r.postID)
			}
			if stale, err := w.service.Action(action); err != nil || stale.Update != nil || !strings.Contains(stale.EphemeralText, "expired") {
				t.Fatalf("consumed action returned %+v, %v", stale, err)
			}
		})
	}
}

func TestWizardActionUsesANewPostWhenPendingCannotBeApplied(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.configs = nil
	openRoomWizard(t, w, r)
	action := roomButton(t, w, r, "Next")
	f.mu.Lock()
	f.missing = map[string]bool{action.PostID: true}
	f.mu.Unlock()
	response, err := w.service.Action(action)
	if err != nil || response.EphemeralText != "" {
		t.Fatalf("Next was rejected: %+v, %v", response, err)
	}
	checkPendingActionUpdate(t, response, action, "Next", controlPostText)
	result := roomButton(t, w, r, "Private profile")
	if result.PostID == action.PostID || len(f.messages()) != 2 || strings.Contains(f.currentCard().Text, actionLoadingText) {
		t.Fatalf("replacement did not publish the result on a new post: %+v, %v", result, f.messages())
	}
}

func waitWizardTest[T any](t *testing.T, ready <-chan T) T {
	t.Helper()
	select {
	case result := <-ready:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("wizard did not reach the expected step")
		var zero T
		return zero
	}
}

func TestWizardRemembersOnlyTheExplicitMessengerChoice(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.configs = nil
	openRoomWizard(t, w, r)
	checkWizardStartGroups(t, f.currentGroups(), "Solo", "Off")
	previous := roomButton(t, w, r, "Solo")
	pressRoomButton(t, w, r, "Solo")
	if stale, err := w.service.Action(previous); err != nil || stale.Update != nil || !strings.Contains(stale.EphemeralText, "expired") {
		t.Fatalf("re-rendering the same view left the consumed option valid: %+v, %v", stale, err)
	}
	pressRoomButton(t, w, r, "Pair")
	if pending := pressRoomButton(t, w, r, "This project"); pending.Update == nil {
		t.Fatal("the wizard Messenger switch did not return a pending update")
	}
	checkWizardStartGroups(t, f.currentGroups(), "Pair", "This project")
	r.mu.Lock()
	r.clearControls()
	r.mu.Unlock()
	openRoomWizard(t, w, r)
	checkWizardStartGroups(t, f.currentGroups(), "Solo", "This project")
	roomButton(t, w, r, "Pair")
	for _, label := range []string{"Next", "Private profile", "No repository", "Codex · GPT-6.1 Sol", "Low"} {
		pressRoomButton(t, w, r, label)
	}
	if len(f.creates) != 1 || f.creates[0].Messenger || f.creates[0].MessengerScope != "" {
		t.Fatalf("Messenger project was used without a repository: %+v", f.creates)
	}
	saved, err := w.service.config(t.Context(), w.owner)
	if err != nil || saved.WizardMessenger != string(session.MessengerProject) {
		t.Fatalf("the repository choice changed the saved preference: %q, %v", saved.WizardMessenger, err)
	}
}

func TestWizardControlsDoNotExpireAndObservationStopsAfterProfiles(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	openRoomWizard(t, w, r)
	start := roomButton(t, w, r, "Next")
	if !r.interaction.expires.IsZero() || r.wizard.stopObserving != nil {
		t.Fatal("the active start controls expire or poll in the background")
	}
	pressRoomButton(t, w, r, "Next")
	if !r.interaction.expires.IsZero() || r.wizard.stopObserving == nil {
		t.Fatal("the active profile controls expire or lack an observer")
	}
	pressRoomButton(t, w, r, "Private profile")
	if !r.interaction.expires.IsZero() || r.wizard.stopObserving != nil {
		t.Fatal("repository controls expire or kept ticking after publication")
	}
	if response, err := w.service.Action(start); err != nil || response.EphemeralText == "" {
		t.Fatalf("an obsolete start action was admitted: %+v, %v", response, err)
	}
}

func TestNewShowsTheActiveWizardOnTheSamePost(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.configs = nil
	postsBeforeWizard := len(f.messages())
	openRoomWizard(t, w, r)
	wizardPostID := r.postID
	pressRoomButton(t, w, r, "Pair")
	pressRoomButton(t, w, r, "All")
	if wizardPostID == "" || len(f.messages()) != postsBeforeWizard+1 {
		t.Fatalf("first new did not create one wizard post: %q, %v", wizardPostID, f.messages())
	}
	newAgain := post{ID: "second-new", ChannelID: r.id, UserID: w.boundUser(), Message: "new"}
	edits := f.cardEdits
	w.onPost(r, newAgain)
	checkWizardStartGroups(t, f.currentGroups(), "Pair", "All")
	if f.cardEdits != edits+1 || r.postID != wizardPostID || len(f.messages()) != postsBeforeWizard+1 {
		t.Fatalf("second new replaced the start post: %q, %v", r.postID, f.messages())
	}
	pressRoomButton(t, w, r, "Next")
	profileStep := f.currentCard().Text
	if !strings.Contains(profileStep, "Choose a ready profile:") || !strings.HasSuffix(profileStep, "\nMessenger: all") {
		t.Fatalf("unexpected profile step: %q", profileStep)
	}
	newAgain.ID = "third-new"
	edits = f.cardEdits
	w.onPost(r, newAgain)
	roomButton(t, w, r, "Private profile")
	if f.cardEdits != edits+1 || f.currentCard().Text != profileStep || r.postID != wizardPostID || len(f.messages()) != postsBeforeWizard+1 {
		t.Fatalf("third new replaced the active step: %q, %q, %v", r.postID, f.currentCard().Text, f.messages())
	}
	for _, next := range []string{"Private profile", "private/repository · GitLab", "Codex · GPT-6.1 Sol", "Low", "Claude · Opus 5.5"} {
		pressRoomButton(t, w, r, next)
		if !strings.HasSuffix(f.currentCard().Text, "\nMessenger: all") {
			t.Fatalf("after %q the Messenger choice is missing: %q", next, f.currentCard().Text)
		}
	}
}

func TestNewRefusesInALinkedRoomWithoutSendingOrCreating(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	command := post{ID: "new-in-linked-room", ChannelID: r.id, UserID: w.boundUser(), Message: " /NeW "}
	w.onPost(r, command)
	if len(f.sent) != 0 || len(f.creates) != 0 {
		t.Fatalf("new reached the conversation service: sends=%v creates=%v", f.sent, f.creates)
	}
	if !strings.Contains(strings.Join(f.messages(), "\n"), "A pair is running in this channel. Close it first with `close`.") {
		t.Fatalf("no linked-room refusal: %v", f.messages())
	}
	if r.interaction != nil || f.cardEdits != 0 {
		t.Fatal("new published a room control post")
	}

	f.ownerMember.Store(false)
	posts, edits := len(f.messages()), f.cardEdits
	w.onPost(r, command)
	if len(f.sent) != 0 || len(f.creates) != 0 || len(f.messages()) != posts || f.cardEdits != edits {
		t.Fatal("new published controls or reached the conversation service after membership loss")
	}
}

func TestWizardShowsRecentRepositoriesAndPaginatesTheFullCatalogue(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.configs = nil
	second := 2
	f.repoPages = map[int]repositories.Page{
		1: {Repositories: []repositories.Repository{{ID: "github:1", Source: repositories.SourceGitHub, PathWithNamespace: "first/repo"}}, NextPage: &second, IncompleteSources: []string{repositories.SourceGitLab}},
		2: {Repositories: []repositories.Repository{{ID: "github:2", Source: repositories.SourceGitHub, PathWithNamespace: "second/repo"}}},
	}
	openRoomWizard(t, w, r)
	pressRoomButton(t, w, r, "Next")
	pressRoomButton(t, w, r, "Private profile")
	roomButton(t, w, r, "private/repository · GitLab")
	if len(f.repoList) != 0 {
		t.Fatal("the recent list fetched the full catalogue")
	}
	pressRoomButton(t, w, r, "More repositories")
	roomButton(t, w, r, "first/repo · GitHub")
	if !strings.Contains(f.currentCard().Text, "GitLab repository results may be incomplete.") {
		t.Fatalf("missing partial source warning: %q", f.currentCard().Text)
	}
	pressRoomButton(t, w, r, "Next")
	roomButton(t, w, r, "second/repo · GitHub")
	pressRoomButton(t, w, r, "Previous")
	roomButton(t, w, r, "first/repo · GitHub")
	if !reflect.DeepEqual(f.repoList, [][2]int{{1, 10}, {2, 10}, {1, 10}}) {
		t.Fatalf("catalogue requests = %+v", f.repoList)
	}
}

func checkWizardStartGroups(t *testing.T, groups []attachment, agent, messenger string) {
	t.Helper()
	expected := []struct {
		title    string
		labels   []string
		selected string
	}{
		{"Agents", []string{"Solo", "Pair"}, agent},
		{"Messenger", []string{"Off", "This project", "All"}, messenger},
		{"New conversation", []string{"Next", "Refresh"}, ""},
	}
	if len(groups) != len(expected) {
		t.Fatalf("wizard groups = %+v", groups)
	}
	for i, group := range groups {
		want := expected[i]
		if group.Title != want.title || len(group.Actions) != len(want.labels) {
			t.Fatalf("wizard group %d = %+v", i, group)
		}
		for j, action := range group.Actions {
			style := ""
			if want.labels[j] == want.selected {
				style = "primary"
			}
			if action.Name != want.labels[j] || action.Style != style {
				t.Fatalf("wizard group %s action %d = %+v, want %s / %s", want.title, j, action, want.labels[j], style)
			}
		}
	}
}

func TestWizardRejectsAStaleMessengerChoiceInAnotherChannel(t *testing.T) {
	f, w, older := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	openRoomWizard(t, w, older)
	newer := w.room("other-channel")
	openRoomWizard(t, w, newer)
	pressRoomButton(t, w, newer, "This project")
	pressRoomButton(t, w, older, "All")
	saved, err := w.savedWizardMessenger(t.Context())
	if err != nil || saved.Mode != session.MessengerProject ||
		!strings.Contains(f.currentCard().Text, "You changed Messenger in another wizard. It is this project now.") {
		t.Fatalf("stale press replaced the setting: %+v, %v, %q", saved, err, f.currentCard().Text)
	}
	w.onPost(older, post{ID: "again", UserID: w.boundUser(), ChannelID: older.id, Message: "new"})
	pressRoomButton(t, w, older, "All")
	saved, err = w.savedWizardMessenger(t.Context())
	if err != nil || saved.Mode != session.MessengerAll {
		t.Fatalf("fresh press did not save All: %+v %v", saved, err)
	}
}

func TestWizardUsesAFreshPostWhenItsEditWindowExpires(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	openRoomWizard(t, w, r)
	old := roomButton(t, w, r, "Next")
	f.mu.Lock()
	f.patchFailures = []int{http.StatusBadRequest}
	f.mu.Unlock()
	pressRoomButton(t, w, r, "Next")
	profile := roomButton(t, w, r, "Private profile")
	if profile.PostID == old.PostID || !strings.Contains(f.currentCard().Text, "Choose a ready profile:") {
		t.Fatalf("expired edit did not replace the post on the intended step: %+v %q", profile, f.currentCard().Text)
	}
	if result, err := w.service.Action(old); err != nil || !strings.Contains(result.EphemeralText, "expired") {
		t.Fatalf("replaced post accepted an old button: %+v %v", result, err)
	}
	f.mu.Lock()
	f.patchFailures = []int{http.StatusBadRequest}
	f.mu.Unlock()
	w.onPost(r, post{ID: "repeat", UserID: w.boundUser(), ChannelID: r.id, Message: "new"})
	if restored := roomButton(t, w, r, "Private profile"); restored.PostID == profile.PostID {
		t.Fatal("repeated New did not recover an expired profile post")
	}
}

func TestWizardObserverPreservesButtonsAndRetriesKnownUpdates(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	openRoomWizard(t, w, r)
	start := roomButton(t, w, r, "Next")
	checks := f.repoGets.Load()
	f.configs[0].SucceededAt = time.Now()
	w.refreshWizard(t.Context(), r, r.wizard)
	if current := roomButton(t, w, r, "Next"); current != start || f.repoGets.Load() != checks {
		t.Fatalf("idle start card changed buttons or read provider access: %+v vs %+v", current, start)
	}
	checks = f.repoGets.Load()
	pressRoomButton(t, w, r, "Pair")
	pressRoomButton(t, w, r, "All")
	if f.repoGets.Load() != checks {
		t.Fatalf("toggles refreshed repository authorization: %d vs %d", f.repoGets.Load(), checks)
	}
	pressRoomButton(t, w, r, "Refresh")
	if f.repoGets.Load() != checks+1 {
		t.Fatal("Refresh did not reauthorize Recent")
	}
	pressRoomButton(t, w, r, "Next")
	profile := roomButton(t, w, r, "Private profile")
	w.refreshWizard(t.Context(), r, r.wizard)
	if got := roomButton(t, w, r, "Private profile"); got != profile {
		t.Fatal("observer rotated an unchanged profile button")
	}
	f.profile.Name = "New profile title"
	f.mu.Lock()
	f.patchFailures = []int{http.StatusServiceUnavailable}
	f.mu.Unlock()
	w.refreshWizard(t.Context(), r, r.wizard)
	if r.interaction != nil {
		t.Fatal("actions remained active after an unconfirmed update")
	}
	w.onPost(r, post{ID: "ordinary", UserID: w.boundUser(), ChannelID: r.id, Message: "Checking progress"})
	w.resumeLinkedRoom(r.id)
	if r.wizard == nil || r.interaction != nil {
		t.Fatal("welcome controls replaced the pending wizard view")
	}
	w.refreshWizard(t.Context(), r, r.wizard)
	changed := roomButton(t, w, r, "New profile title")
	f.mu.Lock()
	repeated := reflect.DeepEqual(f.patchAttempts[len(f.patchAttempts)-2], f.patchAttempts[len(f.patchAttempts)-1])
	f.mu.Unlock()
	if !repeated || changed.PostID != profile.PostID || changed.Context.Action == profile.Context.Action {
		t.Fatalf("observer did not repeat the exact update on the known post: %+v", changed)
	}
}

func TestWizardObserverLeavesReplacementToExplicitNew(t *testing.T) {
	for _, test := range []struct {
		name     string
		failures []int
	}{
		{"expired edit", []int{http.StatusBadRequest}},
		{"deleted after ambiguous patch", []int{http.StatusServiceUnavailable, http.StatusNotFound}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			openRoomWizard(t, w, r)
			old := roomButton(t, w, r, "Create 1")
			card := r.wizard
			posts := len(f.messages())
			f.mu.Lock()
			f.patchFailures = slices.Clone(test.failures)
			before := len(f.patchAttempts)
			f.mu.Unlock()
			// A publication without acknowledgement leaves a known post and
			// controls to retry independently of repository metadata.
			r.interaction = nil
			for range len(test.failures) + 3 {
				w.refreshWizard(t.Context(), r, card)
			}
			f.mu.Lock()
			patches := len(f.patchAttempts) - before
			f.mu.Unlock()
			if len(f.messages()) != posts || patches != len(test.failures) || r.wizard != card || card.stopObserving != nil {
				t.Fatalf("observer replaced or kept retrying the unavailable post: %v, %d PATCH attempts", f.messages(), patches)
			}
			if result, err := w.service.Action(old); err != nil || !strings.Contains(result.EphemeralText, "Send `new`") || len(f.creates) != 0 {
				t.Fatalf("unavailable wizard did not refuse its old Create with directions: %+v %v", result, err)
			}
			openRoomWizard(t, w, r)
			newCreate := roomButton(t, w, r, "Create 1")
			if len(f.messages()) != posts+1 || newCreate.PostID == old.PostID || newCreate.Context.Action == old.Context.Action || r.wizard != card {
				t.Fatalf("explicit New did not restore the same step once: %+v, %v", newCreate, f.messages())
			}
			if result, err := w.service.Action(old); err != nil || result.EphemeralText == "" || len(f.creates) != 0 {
				t.Fatalf("an obsolete Create was accepted after replacement: %+v, %v", result, err)
			}
			pressRoomButton(t, w, r, "Create 1")
			if len(f.creates) != 1 || f.creates[0].IdempotencyKey != w.key("create", newCreate.Context.Action) {
				t.Fatalf("replacement Create was not usable: %+v", f.creates)
			}
		})
	}
}

func TestWizardKeepsItsLastUsableStepWhenRepositoriesFail(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.configs = nil
	openRoomWizard(t, w, r)
	pressRoomButton(t, w, r, "Next")
	f.historyErr = errors.New("temporary history lookup failure")
	pressRoomButton(t, w, r, "Private profile")
	roomButton(t, w, r, "Private profile")
	if got := f.currentCard().Text; !strings.Contains(got, "Repositories are unavailable:") || strings.Contains(got, "Choose a repository:") {
		t.Fatalf("recent repository failure replaced the profile screen: %q", got)
	}
	f.historyErr = nil
	pressRoomButton(t, w, r, "Private profile")
	f.repoError = repositories.ErrUnavailable
	pressRoomButton(t, w, r, "More repositories")
	roomButton(t, w, r, "private/repository · GitLab")
	roomButton(t, w, r, "More repositories")
	if got := f.currentCard().Text; !strings.Contains(got, "Repositories are unavailable:") {
		t.Fatalf("catalog failure did not explain why it kept the current page: %q", got)
	}
}

func TestWizardCanRetryOrContinueWithoutRepositoryDuringProviderOutage(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.configs = nil
	f.repoError = repositories.ErrUnavailable
	openRoomWizard(t, w, r)
	pressRoomButton(t, w, r, "Next")
	profile := roomButton(t, w, r, "Private profile")
	pressRoomButton(t, w, r, "Private profile")
	if text := f.currentCard().Text; !strings.Contains(text, "Repositories are unavailable: repository providers are unavailable.") {
		t.Fatalf("the repository outage lacked a reason: %q", text)
	}
	if retry := roomButton(t, w, r, "Retry"); retry.PostID != profile.PostID {
		t.Fatal("the repository retry did not stay in the wizard")
	}
	pressRoomButton(t, w, r, "Retry")
	roomButton(t, w, r, "Retry")
	pressRoomButton(t, w, r, "No repository")
	f.repoError = nil
	pressRoomButton(t, w, r, "Codex · GPT-6.1 Sol")
	pressRoomButton(t, w, r, "Low")
	if len(f.creates) != 1 || f.creates[0].RepositoryID != "" {
		t.Fatalf("wrong repository-free create: %+v", f.creates)
	}
}

func TestWizardOffersNoRepositoryAfterTheProviderDeadline(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.configs = nil
	openRoomWizard(t, w, r)
	pressRoomButton(t, w, r, "Next")
	// The bounded recent-repository read reports a deadline even though the
	// click still has enough time to render the repository choices.
	f.historyErr = context.DeadlineExceeded
	pressRoomButton(t, w, r, "Private profile")
	if text := f.currentCard().Text; !strings.Contains(text, "Repositories are unavailable: request timed out.") {
		t.Fatalf("timeout reason was lost: %q", text)
	}
	roomButton(t, w, r, "No repository")
	f.historyErr = nil
	pressRoomButton(t, w, r, "Retry")
	roomButton(t, w, r, "private/repository · GitLab")
}

func TestWizardOnlyRetriesAProvenPreWriteCreateFailure(t *testing.T) {
	for _, safe := range []bool{true, false} {
		t.Run(fmt.Sprintf("safe=%t", safe), func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			openRoomWizard(t, w, r)
			for _, label := range []string{"Next", "Private profile", "No repository", "Codex · GPT-6.1 Sol"} {
				pressRoomButton(t, w, r, label)
			}
			f.createError = errors.New("transport disconnected")
			if safe {
				f.createError = &session.CreateNotStartedError{Err: &session.SandboxLimitError{Limit: session.MaxSandboxLimit}}
			}
			pressRoomButton(t, w, r, "Low")
			if len(f.creates) != 1 {
				t.Fatalf("create was retried without a click: %+v", f.creates)
			}
			if !safe {
				if r.wizard != nil || !strings.Contains(strings.Join(f.messages(), "\n"), "could not confirm creation of this room") {
					t.Fatalf("uncertain create offered a retry: %q, %v", f.currentCard().Text, f.messages())
				}
				return
			}
			roomButton(t, w, r, "Low")
			if groups := f.currentGroups(); len(groups) != 2 || !strings.Contains(groups[1].Text, "(the sandbox maximum of 100 is reached; delete a sandbox to create another)") || !strings.Contains(groups[1].Text, "Nothing was created.") {
				t.Fatalf("the confirmed pre-write refusal lost the working step: %+v", groups)
			}
			pressRoomButton(t, w, r, "Retry")
			if groups := f.currentGroups(); len(groups) != 2 {
				t.Fatalf("a repeated refusal duplicated retry controls: %+v", groups)
			}
			f.createError = nil
			pressRoomButton(t, w, r, "Retry")
			if len(f.creates) != 3 || f.creates[1] != f.creates[0] || f.creates[2] != f.creates[0] {
				t.Fatalf("retry changed the create request or key: %+v", f.creates)
			}
			if r.interaction != nil {
				t.Fatal("creation left a room control post")
			}
		})
	}
}

func TestRecentCreateRetryRechecksAccessAndKeepsItsKey(t *testing.T) {
	for _, revoked := range []bool{true, false} {
		t.Run(fmt.Sprintf("revoked=%t", revoked), func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			openRoomWizard(t, w, r)
			create := roomButton(t, w, r, "Create 1")
			f.createError = &session.CreateNotStartedError{Err: errors.New("provider unavailable")}
			pressRoomButton(t, w, r, "Create 1")
			if len(f.creates) != 1 {
				t.Fatalf("create attempts before Retry = %v", f.creates)
			}
			reads := f.repoGets.Load()
			f.createError = nil
			if revoked {
				f.repoError = repositories.ErrNotFound
			}
			pressRoomButton(t, w, r, "Retry")
			if f.repoGets.Load() <= reads {
				t.Fatal("Retry reused the obsolete repository verdict")
			}
			if revoked {
				roomButton(t, w, r, "Next")
				if len(f.creates) != 1 || !strings.Contains(f.currentCard().Text, "That configuration is no longer available: Repository unavailable.") {
					t.Fatalf("Retry bypassed the revocation: %v %q", f.creates, f.currentCard().Text)
				}
				return
			}
			want := w.key("create", create.Context.Action)
			if len(f.creates) != 2 || f.creates[0].IdempotencyKey != want || f.creates[1].IdempotencyKey != want {
				t.Fatalf("Retry changed the original create key or failed to create: %+v", f.creates)
			}
		})
	}
}

func TestManualWizardRecoversFromProfileAndSelectionConflicts(t *testing.T) {
	for _, test := range []struct {
		name           string
		change         func(*roomSettingsFixture, *worker)
		button, notice string
		creates        int
	}{
		{"profile changed before admission", func(f *roomSettingsFixture, _ *worker) { f.profile.Revision++ }, "Private profile", "Profile changed (revision", 0},
		{"profile changed at admission", func(f *roomSettingsFixture, _ *worker) { f.createError = environment.ErrProfileConflict }, "Private profile", "the selected profile changed", 1},
		{"agent unavailable before admission", func(_ *roomSettingsFixture, w *worker) {
			w.service.deps.Integrations = func(context.Context, string) (integrations.Status, error) { return integrations.Status{}, nil }
		}, "Private profile", "Codex is not ready to launch from this profile", 0},
		{"model conflict at admission", func(f *roomSettingsFixture, _ *worker) {
			f.createError = &session.UnsupportedSelectionError{Kind: "codex", Field: "effort"}
		}, "Private profile", "selected model or reasoning effort", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			openRoomWizard(t, w, r)
			for _, label := range []string{"Next", "Private profile", "No repository", "Codex · GPT-6.1 Sol"} {
				pressRoomButton(t, w, r, label)
			}
			test.change(f, w)
			pressRoomButton(t, w, r, "Low")
			roomButton(t, w, r, test.button)
			if len(f.creates) != test.creates || !strings.Contains(f.currentCard().Text, test.notice) ||
				strings.Contains(strings.Join(f.messages(), "\n"), "could not confirm creation of this room") {
				t.Fatalf("wrong conflict recovery: %d creates, %q, %v", len(f.creates), f.currentCard().Text, f.messages())
			}
			if r.wizard.stopObserving != nil {
				t.Fatal("a failed create left an automatic observer running")
			}
		})
	}
}

func TestWizardRefreshAfterProfileChangeAndFailedCardEdit(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		button string
	}{
		{"refresh after a temporary edit failure", http.StatusServiceUnavailable, "Refresh"},
		{"refresh after the edit window expired", http.StatusBadRequest, "Refresh"},
		{"reselect after a temporary edit failure", http.StatusServiceUnavailable, "Private profile"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			f.profile.Revision = 4
			openRoomWizard(t, w, r)
			for _, label := range []string{"Next", "Private profile", "No repository", "Codex · GPT-6.1 Sol"} {
				pressRoomButton(t, w, r, label)
			}
			f.profile.Revision = 5
			pressRoomButton(t, w, r, "Low")
			if text := f.currentCard().Text; !strings.Contains(text, "Profile changed (revision 4 → 5)") {
				t.Fatalf("expected the profile conflict on the posted card, got %q", text)
			}

			click := roomButton(t, w, r, test.button)
			card := r.wizard
			f.profile.Revision = 6
			f.mu.Lock()
			f.patchFailures = []int{test.status}
			f.mu.Unlock()
			w.refreshWizard(t.Context(), r, card)
			if text := f.currentCard().Text; !strings.Contains(text, "Profile changed (revision 4 → 5)") {
				t.Fatalf("the failed edit should leave the old card visible, got %q", text)
			}

			f.profile.Revision = 7
			response, err := w.service.Action(click)
			if err != nil {
				t.Fatal(err)
			}
			if response.Update != nil {
				f.applyActionUpdate(click.PostID, response.Update)
			}
			r.mu.Lock()
			sameWizard := r.wizard == card
			r.mu.Unlock()
			if text := f.currentCard().Text; !sameWizard || !strings.Contains(text, "Choose a ready profile:") || strings.Contains(text, "Profile changed") {
				t.Fatalf("%s did not update the open profile card: %q, callback=%+v", test.button, text, response)
			}
			profile := roomButton(t, w, r, "Private profile")
			wantSamePost := test.status != http.StatusBadRequest
			if (profile.PostID == click.PostID) != wantSamePost {
				t.Fatalf("unexpected post for the refreshed wizard: previous=%s current=%s", click.PostID, profile.PostID)
			}
			for _, label := range []string{"Private profile", "No repository", "Codex · GPT-6.1 Sol", "Low"} {
				pressRoomButton(t, w, r, label)
			}
			if len(f.creates) != 1 || f.creates[0].ProfileRevision != 7 {
				t.Fatalf("create did not use the newly selected revision: %+v", f.creates)
			}
		})
	}
}

func TestWizardProfileClickRechecksTheDisplayedRevision(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.profile.Revision = 4
	openRoomWizard(t, w, r)
	pressRoomButton(t, w, r, "Next")
	f.profile.Revision = 5
	pressRoomButton(t, w, r, "Private profile")
	if text := f.currentCard().Text; len(f.creates) != 0 || !strings.Contains(text, "Profile changed (revision 4 → 5)") {
		t.Fatalf("the click advanced with an obsolete profile: %q, creates=%+v", text, f.creates)
	}
	for _, label := range []string{"Private profile", "No repository", "Codex · GPT-6.1 Sol", "Low"} {
		pressRoomButton(t, w, r, label)
	}
	if len(f.creates) != 1 || f.creates[0].ProfileRevision != 5 {
		t.Fatalf("create did not use the newly selected revision: %+v", f.creates)
	}
}

func TestWizardContinuesAfterAProfileConflictAtCreateAdmission(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.profile.Revision = 4
	openRoomWizard(t, w, r)
	for _, label := range []string{"Next", "Private profile", "No repository", "Codex · GPT-6.1 Sol"} {
		pressRoomButton(t, w, r, label)
	}
	create := roomButton(t, w, r, "Low")
	f.createError = environment.ErrProfileConflict
	pressRoomButton(t, w, r, "Low")
	if text := f.currentCard().Text; !strings.Contains(text, "the selected profile changed") {
		t.Fatalf("admission conflict did not reopen profile selection: %q", text)
	}
	f.createError = nil
	f.profile.Revision = 5
	pressRoomButton(t, w, r, "Refresh")
	if profile := roomButton(t, w, r, "Private profile"); profile.PostID != create.PostID {
		t.Fatalf("admission conflict replaced the wizard post: previous=%s current=%s", create.PostID, profile.PostID)
	}
	for _, label := range []string{"Private profile", "No repository", "Codex · GPT-6.1 Sol", "Low"} {
		pressRoomButton(t, w, r, label)
	}
	if len(f.creates) != 2 || f.creates[0].ProfileRevision != 4 || f.creates[1].ProfileRevision != 5 ||
		f.creates[0].IdempotencyKey == f.creates[1].IdempotencyKey || f.link.link.ConversationID != "new-room" {
		t.Fatalf("the refreshed wizard did not create and attach using revision 5: creates=%+v link=%+v", f.creates, f.link.link)
	}
}

func TestIdleWizardDoesNotPollRepositoryAccessAndRefreshReauthorizes(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	entry := f.seedRecent(t)
	other := entry
	other.RepositoryID = "github:6"
	f.configs = []conversation.RecentConfiguration{entry, other, entry}
	openRoomWizard(t, w, r)
	if f.repoGets.Load() != 2 {
		t.Fatal("opening did not check each unique repository exactly once")
	}
	button := roomButton(t, w, r, "Create 2")
	for range 3 {
		w.refreshWizard(t.Context(), r, r.wizard)
	}
	if f.repoGets.Load() != 2 || r.wizard.stopObserving != nil || roomButton(t, w, r, "Create 2") != button {
		t.Fatalf("idle observer ticks read repository access or replaced controls: %d provider reads", f.repoGets.Load())
	}
	f.mu.Lock()
	f.repoErrors = map[string]error{entry.RepositoryID: repositories.ErrNotFound, other.RepositoryID: repositories.ErrUnavailable}
	f.mu.Unlock()
	pressRoomButton(t, w, r, "Refresh")
	card := f.currentCard()
	if f.repoGets.Load() != 4 || strings.Count(card.Text, "Repository unavailable") != 2 || !strings.Contains(card.Text, "Repository availability unknown") {
		t.Fatalf("explicit Refresh did not distinguish 404 from a provider failure: %d reads, %q", f.repoGets.Load(), card.Text)
	}
	for _, action := range card.Actions {
		if strings.HasPrefix(action.Name, "Create ") {
			t.Fatalf("observer offered unconfirmed repository access: %q", action.Name)
		}
	}
	if stale, err := w.service.Action(button); err != nil || stale.EphemeralText == "" || stale.Update != nil {
		t.Fatalf("observer left an obsolete create actionable: %+v, %v", stale, err)
	}
	f.mu.Lock()
	delete(f.repoErrors, other.RepositoryID)
	f.mu.Unlock()
	pressRoomButton(t, w, r, "Refresh")
	pressRoomButton(t, w, r, "Create 2")
	if f.repoGets.Load() != 7 || len(f.creates) != 1 || f.creates[0].RepositoryID != other.RepositoryID {
		t.Fatalf("Create did not reauthorize the selected repository: %d reads, creates=%+v", f.repoGets.Load(), f.creates)
	}
}

func TestMattermostStartupDoesNotReopenIdleWizard(t *testing.T) {
	f, worker, room := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	openRoomWizard(t, worker, room)
	before := f.repoGets.Load()
	worker.cancel()
	worker.tasks.Wait()

	restarted := connectMembershipTestWorker(t, worker.service, worker.config.ServerURL)
	restarted.discover()
	if restored := restarted.room(room.id); restored.wizard != nil || f.repoGets.Load() != before {
		t.Fatalf("discovery restored an abandoned wizard: %d repository reads", f.repoGets.Load()-before)
	}
}

func TestWizardChecksAnUnreadableMessengerPreferenceBeforeSaving(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	config := w.config
	config.WizardMessenger = string(session.MessengerProject)
	if err := w.service.save(t.Context(), w.owner, config); err != nil {
		t.Fatal(err)
	}
	f.credentials.failRead.Store(true)
	openRoomWizard(t, w, r)
	if !strings.Contains(f.currentCard().Text, wizardMessengerReadWarning) {
		t.Fatalf("missing preference read failure: %q", f.currentCard().Text)
	}
	pressRoomButton(t, w, r, "All")
	saved, err := w.savedWizardMessenger(t.Context())
	if err != nil || saved.Mode != session.MessengerProject ||
		!strings.Contains(f.currentCard().Text, "The saved Messenger setting is this project. Press again to change it.") ||
		strings.Contains(f.currentCard().Text, "another wizard") {
		t.Fatalf("unconfirmed view saved an unseen choice or blamed another wizard: %+v %v %q", saved, err, f.currentCard().Text)
	}
	pressRoomButton(t, w, r, "All")
	saved, err = w.savedWizardMessenger(t.Context())
	if err != nil || saved.Mode != session.MessengerAll {
		t.Fatalf("confirmed press did not save All: %+v %v", saved, err)
	}
}
