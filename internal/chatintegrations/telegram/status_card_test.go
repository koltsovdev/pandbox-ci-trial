package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

type statusCardFixture struct {
	t               *testing.T
	presence        *roomPresence
	links           *testLinks
	role            string
	pinRight        bool
	callsMu         sync.Mutex
	calls           []string
	remote          string
	pinError        bool
	sendError       bool
	editHook        func(context.Context, string) error
	editUnavailable bool
	remoteID        int64
	nextMessageID   int64
	memberChecks    int
}

func newStatusCardFixture(t *testing.T, chatID int64) *statusCardFixture {
	t.Helper()
	w := &worker{service: New(Dependencies{}), config: credentials.TelegramConfig{BotID: testBot, PrivacyOff: true},
		owner: "owner", ctx: t.Context(), client: newClient(botToken), botPacer: delivery.NewPacer(0, nil)}
	w.bound.Store(testOwner)
	link := Link{OwnerID: w.owner, BotID: testBot, ChatID: chatID, ConversationID: "room"}
	generation := "generation"
	store := &testLinks{link: link}
	store.generation.Store(&generation)
	w.service.deps.Links = store
	r := &room{id: chatID, pacer: delivery.NewPacer(0, nil)}
	f := &statusCardFixture{t: t, links: store, role: memberAdministrator, remoteID: 42, nextMessageID: 42,
		presence: &roomPresence{worker: w, room: r, current: linkedRoom{link, generation},
			wake: make(chan struct{}, 1), done: make(chan struct{}), pinChanges: make(chan struct{}, 1)}}
	w.client.http.Transport = roundTripFunc(f.request)
	return f
}

func (f *statusCardFixture) request(request *http.Request) (*http.Response, error) {
	var input struct {
		ChatID    int64  `json:"chat_id"`
		UserID    int64  `json:"user_id"`
		MessageID int64  `json:"message_id"`
		Text      string `json:"text"`
		Quiet     bool   `json:"disable_notification"`
	}
	if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
		f.t.Error(err)
	}
	method := path.Base(request.URL.Path)
	if input.ChatID != f.presence.room.id {
		f.t.Errorf("%s chat ID = %d", method, input.ChatID)
	}
	if method == "getChatMember" {
		f.memberChecks++
		member := chatMember{User: user{ID: input.UserID}, Status: memberRegular}
		if input.UserID == testBot {
			member.Status, member.CanPinMessages = f.role, f.pinRight
		}
		return botOK(member)
	}
	f.callsMu.Lock()
	f.calls = append(f.calls, method)
	f.callsMu.Unlock()
	switch method {
	case "sendMessage":
		if f.sendError {
			return botResponse(503, map[string]any{"ok": false, "error_code": 503})
		}
		f.remote = input.Text
		f.remoteID = f.nextMessageID
	case "editMessageText":
		if input.MessageID != f.remoteID {
			f.t.Errorf("edited message %d", input.MessageID)
		}
		if f.editUnavailable {
			return botResponse(400, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message to edit not found"})
		}
		f.remote = input.Text
		if f.editHook != nil {
			if err := f.editHook(request.Context(), input.Text); err != nil {
				return nil, err
			}
		}
	case "pinChatMessage", "unpinChatMessage":
		if input.MessageID != f.remoteID || (method == "pinChatMessage" && !input.Quiet) {
			f.t.Errorf("%s targeted %d, quiet=%t", method, input.MessageID, input.Quiet)
		}
		if method == "pinChatMessage" && f.pinError {
			return botResponse(400, map[string]any{"ok": false, "error_code": 400})
		}
		return botOK(true)
	case "sendChatAction":
		return botOK(true)
	default:
		f.t.Errorf("unexpected API method %q", method)
	}
	return botOK(message{ID: f.remoteID, Chat: chat{ID: input.ChatID}})
}

func (f *statusCardFixture) requireWrites(want string) {
	f.t.Helper()
	f.callsMu.Lock()
	defer f.callsMu.Unlock()
	if got := strings.Join(f.calls, " "); got != want {
		f.t.Fatalf("Telegram writes = %q, want %q", got, want)
	}
	f.calls = nil
}

func (f *statusCardFixture) mode(mode credentials.ChannelHeaderMode) context.Context {
	w := f.presence.worker
	w.useStatusCardMode(mode)
	_, ctx := w.currentStatusCardPolicy()
	return ctx
}

func statusCardSnapshot() conversation.Snapshot {
	return conversation.Snapshot{ID: "room", SessionID: "sandbox", Status: "active", Participants: []conversation.ParticipantSnapshot{{
		Role:    conversation.Primary,
		Agent:   conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol"},
		Process: &conversation.ProcessInfo{CLIVersion: "0.171.0"},
	}}}
}

func TestTelegramStatusCardNamesTheSandboxAndReplacesAnOldLabel(t *testing.T) {
	f := newStatusCardFixture(t, testOwner)
	worker := f.presence.worker
	worker.service.deps.Sandboxes = roomNameTestSandbox{}
	link := f.presence.current.link
	snapshot := statusCardSnapshot()
	snapshot.ID = link.ConversationID
	mode := credentials.ChannelHeaderWithoutContext
	policy := f.mode(mode)
	card := statusCard{presence: f.presence}
	if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
		t.Fatal(err)
	}
	f.requireWrites("sendMessage pinChatMessage")
	if f.remote != "v0.171.0 · GPT-6.1 Sol · himalia" {
		t.Fatalf("new status card = %q", f.remote)
	}

	f.remote = "Room " + snapshot.ID + " · Active"
	card = statusCard{presence: f.presence}
	if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
		t.Fatal(err)
	}
	f.requireWrites("editMessageText pinChatMessage")
	if f.remote != "v0.171.0 · GPT-6.1 Sol · himalia" || f.remoteID != 42 {
		t.Fatalf("restored card = %q, ID %d", f.remote, f.remoteID)
	}

	snapshot.SessionID = "missing-sandbox"
	mode = credentials.ChannelHeaderFull
	if err := card.reconcile(t.Context(), f.mode(mode), mode, snapshot); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("unexpected lookup failure: %v", err)
	}
	f.requireWrites("")
}

func TestTelegramStatusCardUsesOneQuietPinAndExactID(t *testing.T) {
	for _, chatID := range []int64{testOwner, testGroup} {
		name := "private"
		if chatID == testGroup {
			name = "group"
		}
		t.Run(name, func(t *testing.T) {
			f := newStatusCardFixture(t, chatID)
			snapshot := statusCardSnapshot()
			card := statusCard{presence: f.presence}
			mode := credentials.ChannelHeaderWithoutContext
			policy := f.mode(mode)
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
			if chatID == testGroup {
				f.requireWrites("sendMessage")
				f.pinRight, f.pinError = true, true
				card.pinCheckAfter = time.Now()
				if err := card.reconcile(t.Context(), policy, mode, snapshot); err == nil {
					t.Fatal("expected confirmed pin refusal")
				}
				f.requireWrites("pinChatMessage")
				f.pinError = false
				if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
					t.Fatal(err)
				}
				f.requireWrites("pinChatMessage")
			} else {
				f.requireWrites("sendMessage pinChatMessage")
			}
			if f.links.statusMessageID.Load() != 42 || f.links.seq.Load() != 0 ||
				f.presence.worker.room(f.presence.current.link.ChatID).deliveryDelay.Load() != nil {
				t.Fatal("status card affected its checkpoint, stored ID or delivery pause")
			}
			snapshot.Status = "provisioning"
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
			f.requireWrites("")
			model, limit, percent := snapshot.Participants[0].Agent.Model, int64(200000), int64(42)
			snapshot.Participants[0].Context = &execution.ClaudeContext{Model: model, Used: 84000, Limit: &limit, Percentage: &percent}
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
			f.requireWrites("")
			snapshot.Participants[0].Process.CLIVersion = "0.172.0"
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
			f.requireWrites("editMessageText")
			if strings.Contains(f.remote, "42%") || !strings.HasPrefix(f.remote, "v0.172.0") {
				t.Fatalf("technical-only payload: %q", f.remote)
			}
			t.Logf("Technical pinned card: %s", f.remote)
			mode = credentials.ChannelHeaderFull
			policy = f.mode(mode)
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
			f.requireWrites("editMessageText")
			if !strings.Contains(f.remote, "42% · 84k / 200k") {
				t.Fatalf("full payload without context: %q", f.remote)
			}
			t.Logf("Full pinned card: %s", f.remote)
			mode = credentials.ChannelHeaderWithoutContext
			policy = f.mode(mode)
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
			f.requireWrites("editMessageText")
			mode = credentials.ChannelHeaderOff
			policy = f.mode(mode)
			// Restart with no in-memory knowledge of the previous pin.
			previousText := f.remote
			card = statusCard{presence: f.presence}
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
			f.requireWrites("unpinChatMessage")
			if f.links.statusMessageID.Load() != 42 || f.remoteID != 42 || f.remote != previousText {
				t.Fatal("unpin discarded or changed the stored card")
			}
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
			f.requireWrites("")
		})
	}
}

func TestTelegramStatusCardPausesDuringOutputDelayAndKeepsExplicitCleanup(t *testing.T) {
	f := newStatusCardFixture(t, testOwner)
	p := f.presence
	card := statusCard{presence: p}
	snapshot := statusCardSnapshot()
	mode := credentials.ChannelHeaderWithoutContext
	policy := f.mode(mode)
	if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
		t.Fatal(err)
	}
	f.requireWrites("sendMessage pinChatMessage")

	p.room.deliveryDelay.Store(&outputDelay{linkedRoom: p.current})
	snapshot.Participants[0].Process.CLIVersion = "0.172.0"
	if err := card.reconcile(t.Context(), policy, mode, snapshot); !errors.Is(err, errPresenceOutputDelayed) {
		t.Fatalf("status card with delayed output: %v", err)
	}
	f.requireWrites("")

	mode = credentials.ChannelHeaderOff
	if err := card.reconcile(t.Context(), f.mode(mode), mode, snapshot); err != nil {
		t.Fatal(err)
	}
	f.requireWrites("unpinChatMessage")
	if f.links.statusMessageID.Load() != 42 {
		t.Fatal("explicit cleanup replaced or discarded the stored card")
	}

	p.room.deliveryDelay.Store(nil)
	mode = credentials.ChannelHeaderWithoutContext
	if err := card.reconcile(t.Context(), f.mode(mode), mode, snapshot); err != nil {
		t.Fatal(err)
	}
	f.requireWrites("editMessageText pinChatMessage")
}

func TestTelegramStatusCardRePinsAfterCanceledUnpinAcknowledgement(t *testing.T) {
	f := newStatusCardFixture(t, testGroup)
	f.pinRight = true
	w := f.presence.worker
	full := credentials.ChannelHeaderFull
	var restoredPolicy context.Context
	var remotelyPinned bool
	w.client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		response, err := f.request(request)
		if err != nil {
			return response, err
		}
		switch path.Base(request.URL.Path) {
		case "pinChatMessage":
			remotelyPinned = true
		case "unpinChatMessage":
			remotelyPinned = false
			// Telegram applied the unpin before our mode change cut off the ACK.
			restoredPolicy = f.mode(full)
			response.Body.Close()
			return nil, request.Context().Err()
		}
		return response, nil
	})
	card := statusCard{presence: f.presence}
	snapshot := statusCardSnapshot()
	if err := card.reconcile(t.Context(), f.mode(full), full, snapshot); err != nil || !remotelyPinned {
		t.Fatalf("initial pin failed: %v", err)
	}
	f.requireWrites("sendMessage pinChatMessage")
	id := f.links.statusMessageID.Load()
	off := credentials.ChannelHeaderOff
	offPolicy := f.mode(off)
	if err := card.reconcile(t.Context(), offPolicy, off, snapshot); err != nil ||
		remotelyPinned || restoredPolicy == nil || !errors.Is(offPolicy.Err(), context.Canceled) {
		t.Fatalf("unpin did not take effect before the mode was canceled: %v", err)
	}
	f.requireWrites("unpinChatMessage")
	if err := card.reconcile(t.Context(), restoredPolicy, full, snapshot); err != nil {
		t.Fatal(err)
	}
	f.requireWrites("pinChatMessage")
	if !remotelyPinned || f.links.statusMessageID.Load() != id || f.remoteID != id {
		t.Fatal("Full did not silently re-pin the original card")
	}
}

func TestTelegramStatusCardLeavesUnconfirmedCreateAloneAndFencesOldLink(t *testing.T) {
	f := newStatusCardFixture(t, testOwner)
	mode := credentials.ChannelHeaderWithoutContext
	policy := f.mode(mode)
	snapshot := statusCardSnapshot()
	card := statusCard{presence: f.presence}
	f.sendError = true
	if err := card.reconcile(t.Context(), policy, mode, snapshot); !errors.Is(err, errUnconfirmed) {
		t.Fatalf("unconfirmed create: %v", err)
	}
	f.sendError = false
	if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
		t.Fatal(err)
	}
	f.requireWrites("sendMessage")
	generation := "replacement"
	f.links.generation.Store(&generation)
	card = statusCard{presence: f.presence, id: 42, loaded: true}
	if err := card.reconcile(t.Context(), policy, mode, snapshot); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("retired generation could edit: %v", err)
	}
	off := credentials.ChannelHeaderOff
	if err := card.reconcile(t.Context(), f.mode(off), off, snapshot); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("retired generation could unpin: %v", err)
	}
	f.requireWrites("")
}

type statusSummaryStore struct {
	sandbox        session.Record
	end            context.CancelFunc
	reads          int
	beforeDispatch func()
}

func (s *statusSummaryStore) Get(context.Context, string, string) (session.Record, error) {
	s.reads++
	return s.sandbox, nil
}

func (s *statusSummaryStore) BeginRecapHeader(ctx context.Context, _, _, expected string) (context.Context, func(), error) {
	if s.beforeDispatch != nil {
		s.beforeDispatch()
	}
	var summary string
	if visible := s.sandbox.VisibleRecap(); visible != nil {
		summary = visible.Summary
	}
	if summary != expected {
		return nil, nil, nil
	}
	request, cancel := context.WithCancel(ctx)
	s.end = cancel
	return request, cancel, nil
}

func TestTelegramStatusCardChecksOutputDelayAfterRecapFence(t *testing.T) {
	f := newStatusCardFixture(t, testOwner)
	p := f.presence
	p.worker.service.deps.Sandboxes = &statusSummaryStore{beforeDispatch: func() {
		p.room.deliveryDelay.Store(&outputDelay{linkedRoom: p.current})
	}}
	snapshot := statusCardSnapshot()
	mode := credentials.ChannelHeaderFull
	card := statusCard{presence: p}
	if err := card.reconcile(t.Context(), f.mode(mode), mode, snapshot); !errors.Is(err, errPresenceOutputDelayed) {
		t.Fatalf("status card after output became delayed: %v", err)
	}
	f.requireWrites("")
}

func TestFullStatusCardReconcilesRecapAfterLostEditAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newStatusCardFixture(t, testOwner)
		f.links.statusMessageID.Store(42)
		summary := &statusSummaryStore{sandbox: session.Record{
			DisplayIdentity: &session.DisplayIdentity{Name: "himalia"},
			Recap:           &recap.Record{Summary: "a recap to exclude without context"},
		}}
		f.presence.worker.service.deps.Sandboxes = summary
		snapshot := statusCardSnapshot()
		card := statusCard{presence: f.presence}
		without := credentials.ChannelHeaderWithoutContext
		if err := card.reconcile(t.Context(), f.mode(without), without, snapshot); err != nil {
			t.Fatal(err)
		}
		if summary.reads != 1 || summary.end != nil || f.remote != "v0.171.0 · GPT-6.1 Sol · himalia" {
			t.Fatalf("Without context did not show just the named status: %q", f.remote)
		}
		mode := credentials.ChannelHeaderFull
		policy := f.mode(mode)
		if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
			t.Fatal(err)
		}
		summary.sandbox.TaskDescription = "Review   these changes!"
		if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil ||
			!strings.HasPrefix(f.remote, "Review these changes. ") || strings.Contains(f.remote, "a recap") {
			t.Fatalf("task description did not take precedence: %q, %v", f.remote, err)
		}
		t.Logf("Pinned task description: %s", f.remote)
		summary.sandbox.TaskDescription = ""
		summary.sandbox.Recap = &recap.Record{Summary: "an enabled recap"}
		started := make(chan struct{})
		f.editHook = func(ctx context.Context, _ string) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		done := make(chan error, 1)
		go func() { done <- card.reconcile(t.Context(), policy, mode, snapshot) }()
		<-started
		if !strings.HasPrefix(f.remote, "an enabled recap. ") {
			t.Fatalf("recap must come first: %q", f.remote)
		}
		off := false
		summary.sandbox.RecapEnabled = &off
		summary.end()
		if err := <-done; err == nil {
			t.Fatal("cancelled transport unexpectedly acknowledged edit")
		}
		f.editHook = nil
		if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil || strings.Contains(f.remote, "enabled recap") {
			t.Fatalf("card was not reconciled after disabling recap: %q, %v", f.remote, err)
		}
	})
}

func TestTelegramStatusCardReplacesConfirmedUnavailableMessage(t *testing.T) {
	for _, mode := range []credentials.ChannelHeaderMode{credentials.ChannelHeaderWithoutContext, credentials.ChannelHeaderFull} {
		t.Run(string(mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newStatusCardFixture(t, testOwner)
				f.links.statusMessageID.Store(42)
				f.editUnavailable = true
				f.nextMessageID = 43
				f.mode(mode)
				ctx, cancel := context.WithCancel(t.Context())
				updates := make(chan conversation.Snapshot)
				done := make(chan struct{})
				go func() {
					defer close(done)
					f.presence.runStatusCard(ctx, updates)
				}()
				defer func() { cancel(); <-done }()
				snapshot := statusCardSnapshot()
				updates <- snapshot
				synctest.Wait()
				f.requireWrites("editMessageText")
				f.editUnavailable = false
				for i := 0; i < 3; i++ {
					updates <- snapshot
				}
				synctest.Wait()
				f.requireWrites("")
				time.Sleep(statusCardRetryDelay)
				synctest.Wait()
				f.requireWrites("unpinChatMessage sendMessage pinChatMessage")
				if f.links.statusMessageID.Load() != 43 || f.links.seq.Load() != 0 {
					t.Fatal("replacement was not stored on the same link without changing replay")
				}
				updates <- snapshot
				synctest.Wait()
				f.requireWrites("")
			})
		})
	}
}

func TestTelegramStatusCardMissingPinRightsDoNotUseOutputSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newStatusCardFixture(t, testGroup)
		f.presence.room.pacer = delivery.NewPacer(groupWriteInterval, nil)
		mode := credentials.ChannelHeaderWithoutContext
		policy := f.mode(mode)
		snapshot := statusCardSnapshot()
		card := statusCard{presence: f.presence}
		reconcile := func() {
			t.Helper()
			if err := card.reconcile(t.Context(), policy, mode, snapshot); err != nil {
				t.Fatal(err)
			}
		}
		reconcile()
		f.requireWrites("sendMessage")
		w := f.presence.worker
		w.service.worker = w
		config := w.config
		config.StatusCardMode = mode
		if !w.service.settings(w.owner, config).StatusCardPinUnavailable {
			t.Fatal("pin denial did not surface in Settings")
		}
		if f.memberChecks != 2 {
			t.Fatalf("first send used %d membership checks", f.memberChecks)
		}
		for i := 0; i < 5; i++ {
			time.Sleep(groupWriteInterval)
			reconcile()
		}
		if f.memberChecks != 2 {
			t.Fatalf("stable denial was checked %d times", f.memberChecks)
		}
		time.Sleep(time.Until(card.pinCheckAfter))
		reconcile()
		f.requireWrites("")
		if f.memberChecks != 4 {
			t.Fatalf("expired denial made %d checks, want one bot and owner recheck", f.memberChecks-2)
		}
		now := time.Now()
		err := f.presence.room.pacer.Attempt(t.Context(), func(context.Context) error { return nil }, func(context.Context) error { return nil })
		if err != nil || !time.Now().Equal(now) {
			t.Fatalf("the pin permission probe used an output slot: elapsed %s, err %v", time.Since(now), err)
		}
		f.pinRight = true
		card.checkMembership = true
		card.pinCheckAfter = time.Time{}
		reconcile()
		f.requireWrites("pinChatMessage")
		if w.service.settings(w.owner, config).StatusCardPinUnavailable {
			t.Fatal("verified recovery did not clear the Settings warning")
		}
	})
}

func TestTelegramStatusCardPinWarningRechecksOnEnableAndClearsOnStop(t *testing.T) {
	f := newStatusCardFixture(t, testGroup)
	c := statusCard{presence: f.presence}
	snapshot := statusCardSnapshot()
	w := f.presence.worker
	w.service.worker = w
	reconcile := func(mode credentials.ChannelHeaderMode, wantWarning bool) {
		t.Helper()
		current, policy := w.currentStatusCardPolicy()
		if current != mode {
			policy = f.mode(mode)
		}
		if err := c.reconcile(t.Context(), policy, mode, snapshot); err != nil {
			t.Fatal(err)
		}
		config := w.config
		config.StatusCardMode = mode
		if got := w.service.settings(w.owner, config).StatusCardPinUnavailable; got != wantWarning {
			t.Fatalf("pin warning in %s/%s = %v, want %v", mode, snapshot.Status, got, wantWarning)
		}
	}
	technical := credentials.ChannelHeaderWithoutContext
	reconcile(technical, true)
	f.requireWrites("sendMessage")
	reconcile(credentials.ChannelHeaderOff, false)
	f.requireWrites("")
	reconcile(technical, true)
	f.requireWrites("")
	snapshot.Status = string(conversation.StatusStopped)
	snapshot.Participants[0].Process.CLIVersion = "0.172.0"
	reconcile(technical, false)
	f.requireWrites("editMessageText")
}

func TestFullTelegramStatusCardStopsPollingOnTerminalState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newStatusCardFixture(t, testOwner)
		source := &presenceSource{}
		current := &conversation.Conversation{ID: "room", SessionID: "sandbox", Status: conversation.StatusActive,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol"}}}}
		source.current.Store(current)
		f.presence.source = source
		f.mode(credentials.ChannelHeaderFull)

		ctx, cancel := context.WithCancel(t.Context())
		go f.presence.run(ctx)
		defer func() { cancel(); <-f.presence.done }()
		synctest.Wait()
		f.requireWrites("sendMessage pinChatMessage")
		terminal := *current
		terminal.Status = conversation.StatusStopped
		source.current.Store(&terminal)
		f.presence.refresh()
		time.Sleep(presenceReadInterval)
		synctest.Wait()
		f.requireWrites("")
		reads := source.reads.Load()
		time.Sleep(3 * (presencePollInterval + presenceReadInterval))
		synctest.Wait()
		if source.reads.Load() != reads {
			t.Fatal("presence kept polling a terminal room")
		}
		f.requireWrites("")
		f.mode(credentials.ChannelHeaderOff)
		synctest.Wait()
		f.requireWrites("unpinChatMessage")
	})
}
