package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

type roomSettingsFixture struct {
	Conversations
	Repositories
	credentials   *inboundCredentials
	ownerMember   atomic.Bool
	botMember     atomic.Bool
	memberError   atomic.Bool
	accessReads   atomic.Int32
	link          roomSettingsLinks
	snapshot      conversation.Conversation
	configs       []conversation.RecentConfiguration
	profile       environment.Profile
	profileRead   func(context.Context) error
	repoError     error
	repoErrors    map[string]error
	historyErr    error
	channelInput  post
	repoGets      atomic.Int32
	repoPages     map[int]repositories.Page
	repoList      [][2]int
	sandbox       session.Record
	reads         int
	creates       []conversation.CreateRequest
	createError   error
	selectModel   func(conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error)
	messenger     []session.MessengerMode
	sent          []conversation.SendRequest
	operation     func(conversation.OperationRequestInput) (conversation.Operation, error)
	mu            sync.Mutex
	groups        []attachment
	card          attachment
	cards         []attachment
	cardEdits     int
	patchFailures []int
	patchAttempts [][]attachment
	posts         []string
	pending       map[string]string
	pendingReads  chan string
	expired       map[string]bool
	missing       map[string]bool
}

type roomSettingsLinks struct {
	replayLinkStore
	lookups      atomic.Int64
	failLookupAt atomic.Int64
}

func (l *roomSettingsLinks) MattermostLink(ctx context.Context, instance, channel string) (Link, error) {
	if l.lookups.Add(1) == l.failLookupAt.Load() {
		return Link{}, context.DeadlineExceeded
	}
	return l.replayLinkStore.MattermostLink(ctx, instance, channel)
}

func (f *roomSettingsFixture) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodGet && (req.URL.Path == "/api/v4/channels/channel" || strings.Contains(req.URL.Path, "/members/")) {
		f.accessReads.Add(1)
	}
	reply := json.NewEncoder(out)
	if f.channelInput.ID != "" && req.URL.Path == "/api/v4/posts/"+f.channelInput.ID && req.Method == http.MethodGet {
		_ = reply.Encode(f.channelInput)
		return
	}
	switch req.URL.Path {
	case "/api/v4/channels/channel", "/api/v4/channels/other-channel":
		_ = reply.Encode(channel{ID: strings.TrimPrefix(req.URL.Path, "/api/v4/channels/"), Type: "P"})
	case "/api/v4/channels/channel/posts":
		posts := channelPostList{Order: []string{}, Posts: map[string]post{}}
		if req.URL.Query().Get("after") == "" && req.URL.Query().Get("before") == "" {
			boundary := post{ID: "creation-boundary", ChannelID: "channel", UserID: "new-bot", CreateAt: 10}
			posts.Order = []string{boundary.ID}
			posts.Posts = map[string]post{boundary.ID: boundary}
		} else if req.URL.Query().Get("after") == "creation-boundary" && f.channelInput.ID != "" {
			posts.Order = []string{f.channelInput.ID}
			posts.Posts[f.channelInput.ID] = f.channelInput
		}
		_ = reply.Encode(posts)
	case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/other-channel/members/new-bot":
		if !f.botMember.Load() {
			http.NotFound(out, req)
		}
	case "/api/v4/channels/channel/members/new-owner", "/api/v4/channels/other-channel/members/new-owner":
		if f.memberError.Load() {
			out.WriteHeader(http.StatusServiceUnavailable)
		} else if !f.ownerMember.Load() {
			http.NotFound(out, req)
		}
	case "/api/v4/posts/peer-root":
		_ = reply.Encode(post{ID: "peer-root", ChannelID: "channel", UserID: "new-bot", Props: map[string]any{
			threadConversationProp: "linked-room", threadGenerationProp: "existing-link", threadRoleProp: "peer",
		}})
	case "/api/v4/config/client":
		_ = reply.Encode(map[string]string{"MaxPostSize": "16383"})
	case "/api/v4/posts":
		var p post
		_ = json.NewDecoder(req.Body).Decode(&p)
		f.mu.Lock()
		message := p.Message
		if message == "" && p.Props["attachments"] != nil {
			encoded, _ := json.Marshal(p.Props["attachments"])
			message = string(encoded)
		}
		f.posts = append(f.posts, message)
		id := fmt.Sprintf("controls-%d", len(f.posts))
		if props := p.Props["attachments"]; props != nil {
			groupsJSON, _ := json.Marshal(props)
			var groups []attachment
			_ = json.Unmarshal(groupsJSON, &groups)
			f.displayCard(p.Message, groups)
		}
		f.mu.Unlock()
		p.ID, p.UserID = id, "new-bot"
		_ = reply.Encode(p)
	default:
		id, controls := strings.CutPrefix(req.URL.Path, "/api/v4/posts/")
		if controls && strings.HasPrefix(id, "controls-") && req.Method == http.MethodGet {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.missing[id] {
				http.NotFound(out, req)
				return
			}
			if f.pendingReads != nil {
				select {
				case f.pendingReads <- f.pending[id]:
				default:
				}
			}
			_ = reply.Encode(post{ID: id, Props: map[string]any{pendingActionProp: f.pending[id]}})
			return
		}
		id, patch := strings.CutSuffix(id, "/patch")
		if !controls || !strings.HasPrefix(id, "controls-") || !patch {
			http.NotFound(out, req)
			return
		}
		var body struct {
			Message string
			Props   struct{ Attachments []attachment }
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.patchAttempts = append(f.patchAttempts, body.Props.Attachments)
		if f.expired[id] {
			f.mu.Unlock()
			out.WriteHeader(http.StatusBadRequest)
			_ = reply.Encode(map[string]string{"id": postEditTimeLimitError})
			return
		}
		if len(f.patchFailures) > 0 {
			status := f.patchFailures[0]
			f.patchFailures = f.patchFailures[1:]
			if status == http.StatusBadRequest {
				if f.expired == nil {
					f.expired = make(map[string]bool)
				}
				f.expired[id] = true
			}
			f.mu.Unlock()
			out.WriteHeader(status)
			if status == http.StatusBadRequest {
				_ = reply.Encode(map[string]string{"id": postEditTimeLimitError})
			}
			return
		}
		delete(f.pending, id)
		f.displayCard(body.Message, body.Props.Attachments)
		f.cards = append(f.cards, f.card)
		f.cardEdits++
		f.mu.Unlock()
	}
}

func (f *roomSettingsFixture) displayCard(message string, groups []attachment) {
	f.groups = groups
	if len(groups) == 0 {
		f.card = attachment{Text: message}
		return
	}
	f.card = groups[0]
	if message != controlPostText {
		f.card.Text = message
	}
	for _, group := range groups[1:] {
		f.card.Text += "\n" + group.Text
		f.card.Actions = append(f.card.Actions, group.Actions...)
	}
}

func (f *roomSettingsFixture) applyActionUpdate(id string, update *actionUpdate) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pending == nil {
		f.pending = make(map[string]string)
	}
	f.pending[id] = update.Props[pendingActionProp].(string)
	f.displayCard(update.Message, update.Props["attachments"].([]attachment))
}

func (f *roomSettingsFixture) ListEnvironmentProfiles(ctx context.Context, _ string) ([]environment.Profile, error) {
	if f.profileRead != nil {
		if err := f.profileRead(ctx); err != nil {
			return nil, err
		}
	}
	return []environment.Profile{f.profile}, nil
}

type roomFixtureRepositories struct{ *roomSettingsFixture }

func (r roomFixtureRepositories) List(_ context.Context, _, _ string, page, size int) (repositories.Page, error) {
	r.repoList = append(r.repoList, [2]int{page, size})
	return r.repoPages[page], r.repoError
}

func (r roomFixtureRepositories) Get(_ context.Context, _, id string) (repositories.Repository, error) {
	r.repoGets.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	err, exists := r.repoErrors[id]
	if !exists {
		err = r.repoError
	}
	return repositories.Repository{ID: id, Source: repositories.SourceGitLab, PathWithNamespace: "private/repository"}, err
}

func (f *roomSettingsFixture) RecentRepositories(_ context.Context, _ string, after *session.RecentRepository, _ int) ([]session.RecentRepository, error) {
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	if after != nil {
		return nil, nil
	}
	return []session.RecentRepository{{RepositoryID: "123"}}, nil
}

type roomFixtureSandboxes struct{ *roomSettingsFixture }

func (r roomFixtureSandboxes) Get(context.Context, string, string) (session.Record, error) {
	return r.sandbox, nil
}

func (f *roomSettingsFixture) RecentConfigurations(context.Context, string) ([]conversation.RecentConfiguration, error) {
	return f.configs, nil
}

func (f *roomSettingsFixture) Get(context.Context, string, string) (conversation.Conversation, error) {
	f.reads++
	return f.snapshot, nil
}

func (f *roomSettingsFixture) Create(_ context.Context, request conversation.CreateRequest) (conversation.Conversation, error) {
	f.creates = append(f.creates, request)
	if f.createError != nil {
		return conversation.Conversation{}, f.createError
	}
	return conversation.Conversation{ID: "new-room", Status: conversation.StatusStopped}, nil
}

func (*roomSettingsFixture) Events(_ context.Context, _, id string, _ uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	return nil, nil, conversation.Conversation{ID: id, Status: conversation.StatusStopped}, nil
}

func (f *roomSettingsFixture) SendMessage(_ context.Context, request conversation.SendRequest) (conversation.Message, error) {
	f.sent = append(f.sent, request)
	return conversation.Message{}, nil
}

func (f *roomSettingsFixture) RequestOperation(_ context.Context, request conversation.OperationRequestInput) (conversation.Operation, error) {
	return f.operation(request)
}

func (f *roomSettingsFixture) ChangeParticipantSelection(_ context.Context, request conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error) {
	return f.selectModel(request)
}

func (f *roomSettingsFixture) ChangeMessenger(_ context.Context, owner, id string, target, expected session.MessengerMode) (conversation.MessengerChangeResult, error) {
	f.messenger = append(f.messenger, target, expected)
	if owner != "owner" || id != f.snapshot.ID || expected != f.sandbox.MessengerMode() || !target.Enabled() {
		return conversation.MessengerChangeResult{}, conversation.ErrInvalidInput
	}
	f.sandbox.Messenger = target == session.MessengerAll
	f.sandbox.MessengerScope = ""
	if target == session.MessengerProject {
		f.sandbox.MessengerScope = string(target)
	}
	return conversation.MessengerChangeResult{Mode: target, Changed: true}, nil
}

func newRoomSettingsFixture(t *testing.T, linked bool) (*roomSettingsFixture, *worker, *room) {
	t.Helper()
	return roomSettingsWithServer(t, httptest.NewServer, linked)
}

func roomSettingsWithServer(t *testing.T, serve func(http.Handler) *httptest.Server, linked bool) (*roomSettingsFixture, *worker, *room) {
	t.Helper()
	f := &roomSettingsFixture{}
	f.ownerMember.Store(true)
	f.botMember.Store(true)
	server := serve(f)
	t.Cleanup(server.Close)
	vault, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.credentials = &inboundCredentials{}
	credentialService, err := credentials.NewService(f.credentials, vault)
	if err != nil {
		t.Fatal(err)
	}
	s := New(Dependencies{
		Credentials: credentialService, RepositoryHistory: f,
		Links: &f.link, Conversations: f, Profiles: f, Repositories: roomFixtureRepositories{f},
		Sandboxes: roomFixtureSandboxes{f},
		Integrations: func(context.Context, string) (integrations.Status, error) {
			var status integrations.Status
			status.Codex.CanLaunch, status.Claude.CanLaunch = true, true
			return status, nil
		},
	})
	w := connectMembershipTestServer(t, s, server)
	w.config.PublicURL = server.URL
	if err := s.save(t.Context(), w.owner, w.config); err != nil {
		t.Fatal(err)
	}
	r := w.room("channel")
	if linked {
		f.link.link = Link{Instance: w.server, ChannelID: r.id, ConversationID: "linked-room"}
		f.snapshot = conversation.Conversation{ID: "linked-room", SessionID: "sandbox", Status: conversation.StatusActive,
			Participants: []conversation.Participant{
				{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}},
				{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol", Effort: "low"}},
			}}
	}
	return f, w, r
}

func postRoomCommand(w *worker, r *room, id, root, word string) {
	p := post{ID: id, RootID: root, ChannelID: r.id, UserID: w.boundUser(), Message: word}
	if command := commandWord(p); command == "cancel" || command == "close" && root == "" {
		w.enqueuePost(p)
		w.tasks.Wait()
		return
	}
	w.onPost(r, p)
}

func roomButton(t *testing.T, w *worker, r *room, label string) ActionRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.interaction != nil {
		for id, item := range r.interaction.choices {
			if item.label == label {
				owner := w.boundUser()
				return ActionRequest{UserID: owner, ChannelID: r.id, PostID: r.postID,
					Context: actionContext{Action: id, Signature: w.signature(owner, r.id, r.postID, id)}}
			}
		}
	}
	t.Fatalf("missing %q in current room controls", label)
	return ActionRequest{}
}

func pressRoomButton(t *testing.T, w *worker, r *room, label string) ActionResponse {
	t.Helper()
	response := submitRoomButton(t, w, r, label)
	// The action owns the room lock until it has published its next view.
	// Wizard observers can outlive the action.
	r.mu.Lock()
	wizardOpen := r.wizard != nil
	r.mu.Unlock()
	if !wizardOpen {
		w.tasks.Wait()
	}
	return response
}

func submitRoomButton(t *testing.T, w *worker, r *room, label string) ActionResponse {
	t.Helper()
	action := roomButton(t, w, r, label)
	response, err := w.service.Action(action)
	if err != nil || response.EphemeralText != "" {
		t.Fatalf("%s: %+v, %v", label, response, err)
	}
	if response.Update != nil {
		fixture := w.service.deps.Profiles.(*roomSettingsFixture)
		message := controlPostText
		if strings.HasPrefix(label, "Switch to ") {
			message = "Saving Messenger settings… If this message stays here, send `messenger` to check the current position."
		}
		checkPendingActionUpdate(t, response, action, label, message)
		fixture.applyActionUpdate(action.PostID, response.Update)
	}
	return response
}

func (f *roomSettingsFixture) seedRecent(t *testing.T) conversation.RecentConfiguration {
	t.Helper()
	now := time.Now()
	r := environment.Resolution{
		ResolvedAt: now, ValidUntil: now.Add(time.Hour), Platform: "linux/arm64", BuildContract: environment.LegacyWorkspaceBuildContract, BuildInputDigest: "lock",
		LocalImage: artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/arm64"},
		Tools:      []environment.Tool{{ID: "codex", Version: "1", SourceIdentity: "npm:codex@1"}, {ID: "claude", Version: "1", SourceIdentity: "npm:claude@1"}},
	}
	r.WorkspaceImage = r.LocalImage.ImageID
	var err error
	r.WorkspaceBuildKey, r.EnvironmentFingerprint, err = r.Identity()
	if err != nil {
		t.Fatal(err)
	}
	f.profile = environment.Profile{ID: "private-profile", Name: "Private profile", Revision: 7, Status: "ready", Ready: &r,
		Definition: environment.Definition{Tools: []environment.ToolChoice{
			{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1"}},
			{ID: "claude", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1"}},
		}}}
	f.profile.PublishedDefinition = f.profile.Definition.PublicationDefinition()
	if admission := f.profile.DecideAdmission(now); admission.State != environment.AdmissionAdmitted {
		t.Fatalf("fixture profile is not admitted: %+v", admission)
	}
	entry := conversation.RecentConfiguration{Configuration: conversation.Configuration{
		ProfileID: f.profile.ID, ProfileRevision: f.profile.Revision, ReleaseID: r.ReleaseID(), RepositoryID: "123",
		MessengerScope: string(session.MessengerProject), Participants: []conversation.ConfiguredParticipant{
			{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.2-sol", Effort: "xhigh", ServiceTier: "fast"}},
			{Role: conversation.Peer, Agent: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}},
		},
	}}
	f.configs = []conversation.RecentConfiguration{entry}
	return entry
}

func (f *roomSettingsFixture) currentCard() attachment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.card
}

func (f *roomSettingsFixture) currentGroups() []attachment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]attachment(nil), f.groups...)
}

func (f *roomSettingsFixture) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.posts...)
}

func openRoomWizard(t *testing.T, w *worker, r *room) {
	t.Helper()
	w.onPost(r, post{ID: "start-new", ChannelID: r.id, UserID: w.boundUser(), Message: " NeW "})
	roomButton(t, w, r, "Next")
}

func TestRecentCreatesTheExactConfigurationInOneClick(t *testing.T) {
	for _, test := range []struct {
		button, access string
		full           bool
	}{
		{"Create 1", "Full access", true}, {"Create 2", "Restricted access", false},
	} {
		t.Run(test.access, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			entry := f.seedRecent(t)
			elevated := entry
			elevated.AgentFullAccess = true
			f.configs = append([]conversation.RecentConfiguration{elevated}, f.configs...)
			openRoomWizard(t, w, r)
			recent := f.currentGroups()[0]
			for _, want := range []string{"Pair", "Private profile", "private/repository · GitLab", "GPT-6.2 Sol · Extra High · fast",
				"Opus 5.5 · High", "restricted access", "messenger: this project"} {
				if !strings.Contains(recent.Text, want) {
					t.Fatalf("missing %q in %q", want, recent.Text)
				}
			}
			if len(recent.Actions) != 2 || recent.Actions[0].Name != "Create 1" || recent.Actions[1].Name != "Create 2" {
				t.Fatalf("recent access variants are not offered: %+v", recent.Actions)
			}
			control := roomButton(t, w, r, test.button)
			intruder := control
			intruder.UserID = "another-member"
			if _, err := w.service.Action(intruder); err != ErrActionForbidden || len(f.creates) != 0 {
				t.Fatalf("another member used %s: %v", test.button, err)
			}
			pressRoomButton(t, w, r, test.button)
			if response, err := w.service.Action(control); err != nil || !strings.Contains(response.EphemeralText, "expired") {
				t.Fatalf("a duplicate %s was not rejected: %+v %v", test.button, response, err)
			}
			if len(f.creates) != 1 {
				t.Fatalf("creates=%+v", f.creates)
			}
			request := f.creates[0]
			want := conversation.CreateRequest{
				OwnerID: "owner", IdempotencyKey: w.key("create", control.Context.Action), ProfileID: entry.ProfileID, ProfileRevision: entry.ProfileRevision,
				ReleaseID: entry.ReleaseID, RepositoryID: entry.RepositoryID, MessengerScope: entry.MessengerScope, AgentFullAccess: test.full,
				Primary: entry.Participants[0].Agent, Peer: &entry.Participants[1].Agent,
			}
			if !reflect.DeepEqual(request, want) || f.link.link.ConversationID != "new-room" {
				t.Fatalf("created %+v, want %+v, link=%+v", request, want, f.link.link)
			}
		})
	}
}

func TestRecentShowsUnavailableConfigurationsWithoutACreateButton(t *testing.T) {
	for _, test := range []struct {
		name   string
		reason string
		change func(*roomSettingsFixture)
	}{
		{"profile revision", "Profile changed (revision", func(f *roomSettingsFixture) { f.profile.Revision++ }},
		{"release", "Profile release changed", func(f *roomSettingsFixture) { f.configs[0].ReleaseID = "older-release" }},
		{"repository", "Repository unavailable", func(f *roomSettingsFixture) { f.repoError = repositories.ErrNotFound }},
		{"catalog", "Model or effort is no longer offered", func(f *roomSettingsFixture) { f.configs[0].Participants[0].Agent.Model = "obsolete" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			test.change(f)
			openRoomWizard(t, w, r)
			card := f.currentCard()
			if !strings.Contains(card.Text, test.reason) {
				t.Fatalf("missing reason %q in %q", test.reason, card.Text)
			}
			for _, action := range card.Actions {
				if strings.HasPrefix(action.Name, "Create ") {
					t.Fatalf("offered unavailable configuration: %s", action.Name)
				}
			}
		})
	}
}

func TestRecentRechecksAvailabilityWhenCreateIsPressed(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	openRoomWizard(t, w, r)
	f.profile.Revision++
	pressRoomButton(t, w, r, "Create 1")
	roomButton(t, w, r, "Next")
	if len(f.creates) != 0 || !strings.Contains(f.currentCard().Text, "Profile changed (revision") {
		t.Fatalf("unexpected create after profile changed: %+v, %q", f.creates, f.currentCard().Text)
	}
}

func TestSelectionRefusalReadsCurrentChoice(t *testing.T) {
	for _, test := range []struct{ code, notice string }{
		{"participant_turn_running", "running a turn"},
		{"participant_start_unsettled", "still has work in progress"},
		{"participant_ending", "still has work in progress"},
		{"conversation_stopped", "no longer active"},
		{"participant_input_pending", "still has work in progress"},
		{"participant_turn_unknown", "cannot yet confirm"},
		{"selection_stale", "model or reasoning effort changed"},
		{"checking_background_work", "checking for background work"},
		{"participant_work_pending", "cannot yet confirm"},
		{"unknown_code", "did not confirm the change"},
	} {
		t.Run(test.code, withVirtualTime(func(t *testing.T) {
			f, w, r := roomSettingsWithServer(t, pipeServer, true)
			postRoomCommand(w, r, "model", "peer-root", "/MoDeL")
			// An action can hold the room mutex across retries. Wait on
			// its task so synctest can advance the retry timer.
			press := func(label string) {
				t.Helper()
				submitRoomButton(t, w, r, label)
				w.tasks.Wait()
			}
			press("Codex · GPT-6.2 Sol")
			press("Extra High")
			var got conversation.SelectionChangeRequest
			attempts := 0
			f.selectModel = func(request conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error) {
				got = request
				attempts++
				if card := f.currentCard(); !strings.HasPrefix(card.Text, "Saving the model and reasoning effort…") || len(card.Actions) != 0 {
					t.Errorf("selection submitted without Saving state: %+v", card)
				}
				f.snapshot.Participants[1].Spec.Model = "gpt-6.2-astra"
				f.snapshot.Participants[1].Spec.Effort = "medium"
				return conversation.SelectionChangeResult{}, &conversation.SelectionChangeRefusal{Code: test.code, Message: "V1 refused this change"}
			}
			press("Confirm")
			want := conversation.SelectionChangeRequest{OwnerID: "owner", ConversationID: "linked-room", Role: conversation.Peer,
				Model: "gpt-6.2-sol", Effort: "xhigh", Expected: conversation.ModelEffort{Model: "gpt-6.1-sol", Effort: "low"}}
			wantAttempts := 1
			if test.code == "checking_background_work" {
				wantAttempts = 3
			}
			if text := f.currentCard().Text; got != want || attempts != wantAttempts || !strings.Contains(text, test.notice) ||
				strings.Contains(text, "V1") || len(f.currentCard().Actions) != 0 {
				t.Fatalf("request=%+v current=%q", got, f.currentCard().Text)
			}
			postRoomCommand(w, r, "read-model", "peer-root", "model")
			if !strings.Contains(f.currentCard().Text, "GPT-6.2 Astra · Medium") {
				t.Fatalf("typed retry did not read current choice: %q", f.currentCard().Text)
			}
		}))
	}
}

func TestModelCommandRepeatsAfterLinkLookupFailure(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	var changes int
	f.selectModel = func(conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error) {
		changes++
		return conversation.SelectionChangeResult{Changed: true}, nil
	}
	postRoomCommand(w, r, "model", "peer-root", "model")
	oldAction := roomButton(t, w, r, "Confirm")
	f.link.failLookupAt.Store(f.link.lookups.Load() + 1)
	pressRoomButton(t, w, r, "Confirm")
	if changes != 0 || !strings.Contains(strings.Join(f.messages(), "\n"), "Send the command again") {
		t.Fatalf("lookup failure did not stop the write and ask for the command: %v", f.messages())
	}
	if response, err := w.service.Action(oldAction); err != nil || !strings.Contains(response.EphemeralText, "expired") {
		t.Fatalf("failed action remained usable: %+v, %v", response, err)
	}
	postRoomCommand(w, r, "new-model", "peer-root", "model")
	roomButton(t, w, r, "Confirm")
	if changes != 0 {
		t.Fatal("typing the command again repeated the mutation")
	}
}

func TestSelectionUpdatesOnlyTheAddressedParticipant(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	f.selectModel = func(request conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error) {
		p := f.snapshot.Participant(request.Role)
		p.Spec.Model, p.Spec.Effort = request.Model, request.Effort
		return conversation.SelectionChangeResult{Changed: true}, nil
	}
	postRoomCommand(w, r, "model", "peer-root", "model")
	for _, label := range []string{"Codex · GPT-6.2 Sol", "Extra High", "Confirm"} {
		pressRoomButton(t, w, r, label)
	}
	card := f.currentCard()
	if card.Text != "Saved Codex · GPT-6.2 Sol · Extra High for the peer. It takes effect with the participant's next message." || len(card.Actions) != 0 ||
		f.snapshot.Participants[1].Spec.Model != "gpt-6.2-sol" || f.snapshot.Participants[1].Spec.Effort != "xhigh" ||
		f.snapshot.Participants[0].Spec.Model != "claude-opus-5-5" {
		t.Fatalf("selection result = %q, participants = %+v", card.Text, f.snapshot.Participants)
	}
}

func TestMessengerSettingsRequireRepositoryAndUseDisplayedMode(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	f.sandbox.Messenger = true
	postRoomCommand(w, r, "no-repo", "", "messenger")
	if len(f.currentCard().Actions) != 0 || !strings.Contains(strings.Join(f.messages(), "\n"), "requires a repository") || len(f.messenger) != 0 {
		t.Fatalf("Project was offered without a repo: %+v", f.currentCard())
	}
	f.sandbox.RepositoryID = "123"
	postRoomCommand(w, r, "with-repo", "", "/MeSsEnGeR")
	if pending := pressRoomButton(t, w, r, "Switch to this project"); pending.Update == nil {
		t.Fatal("the room Messenger switch did not return a pending update")
	}
	postRoomCommand(w, r, "switch-back", "", "messenger")
	pressRoomButton(t, w, r, "Switch to all")
	if want := []session.MessengerMode{session.MessengerProject, session.MessengerAll, session.MessengerAll, session.MessengerProject}; !reflect.DeepEqual(f.messenger, want) ||
		!strings.Contains(f.currentCard().Text, "Messenger is now set to **all**.") {
		t.Fatalf("changes=%v current=%q", f.messenger, f.currentCard().Text)
	}
	for _, card := range f.cards {
		if strings.Contains(card.Text, "Saving Messenger settings") || strings.Contains(card.Text, "Loading…") {
			t.Fatalf("a REST edit repeated the inline Messenger state: %+v", card)
		}
	}
	if !strings.Contains(strings.Join(f.messages(), "\n"), "Opening Messenger settings…") {
		t.Fatalf("missing Opening message: %q", f.messages())
	}
}

func TestSettingsRejectStaleButtonAfterMembershipOrGenerationLoss(t *testing.T) {
	for _, changed := range []string{"owner", "bot", "generation"} {
		t.Run(changed, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, true)
			f.sandbox = session.Record{RepositoryID: "123", Messenger: true}
			postRoomCommand(w, r, "messenger", "", "messenger")
			switch changed {
			case "owner":
				f.ownerMember.Store(false)
			case "bot":
				f.botMember.Store(false)
			case "generation":
				f.link.mu.Lock()
				f.link.cursor.Generation = "rebound"
				f.link.mu.Unlock()
			}
			pressRoomButton(t, w, r, "Switch to this project")
			if len(f.messenger) != 0 || r.interaction != nil {
				t.Fatal("a signed button remained usable after its authority changed")
			}
		})
	}
}

func TestMessengerCommandCanBeRepeatedAfterUnconfirmedMembership(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	f.memberError.Store(true)
	postRoomCommand(w, r, "first", "", "messenger")
	messages := f.messages()
	if f.reads != 0 || len(messages) != 1 || !strings.Contains(messages[0], "could not verify access") || r.interaction != nil {
		t.Fatalf("expected plain retry text without reading: reads=%d messages=%v", f.reads, messages)
	}
	f.memberError.Store(false)
	f.sandbox = session.Record{RepositoryID: "123", Messenger: true}
	postRoomCommand(w, r, "second", "", "messenger")
	roomButton(t, w, r, "Switch to this project")
}

func TestRecentCreateRejectsLinkAcquiredAfterRendering(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	openRoomWizard(t, w, r)
	f.link.link = Link{Instance: w.server, ChannelID: r.id, ConversationID: "other-room"}
	pressRoomButton(t, w, r, "Create 1")
	if len(f.creates) != 0 || !strings.Contains(strings.Join(f.messages(), "\n"), "room has changed") || r.interaction != nil || strings.Contains(f.currentCard().Text, actionLoadingText) {
		t.Fatalf("recent button ignored changed channel link: messages=%v creates=%v", f.messages(), f.creates)
	}
}
