package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

type recapFixtureSandboxes struct {
	roomFixtureSandboxes
	writes  int
	webWins bool
}

func (s *recapFixtureSandboxes) SetRecapEnabled(_ context.Context, owner, id string, expected int64, next bool) (session.Record, error) {
	s.writes++
	if owner != "owner" || id != s.sandbox.ID || expected != s.sandbox.RecapSettingRevision {
		return session.Record{}, fmt.Errorf("wrong target %s/%s @%d", owner, id, expected)
	}
	if s.webWins {
		s.sandbox.RecapSettingRevision++
		return s.sandbox, recap.ErrRevisionConflict
	}
	s.sandbox.RecapEnabled = &next
	s.sandbox.RecapSettingRevision++
	return s.sandbox, nil
}

func TestRecapToggleConsumesOnlyOwnerCommandAndDeduplicatesAcrossWorkers(t *testing.T) {
	f, w, room := newRoomSettingsFixture(t, true)
	f.link.cursor.Generation = "generation"
	off := false
	f.sandbox = session.Record{ID: "sandbox", LaunchMode: session.LaunchHeadless, RecapEnabled: &off}
	sandboxes := &recapFixtureSandboxes{roomFixtureSandboxes: roomFixtureSandboxes{f}}
	w.service.deps.Sandboxes = sandboxes
	w.channelHeader.update(w.ctx, "", credentials.ChannelHeaderFull)
	postOne := post{ID: "posted-1", UserID: w.boundUser(), ChannelID: room.id, Message: "recap"}
	foreign := postOne
	foreign.UserID = "not-owner"
	w.onPost(room, foreign)
	f.ownerMember.Store(false)
	w.onPost(room, postOne)
	if sandboxes.writes != 0 || len(f.sent) != 0 {
		t.Fatal("unauthorized recap modified the session or reached an agent")
	}
	f.ownerMember.Store(true)
	w.onPost(room, postOne)
	if sandboxes.writes != 1 || !recap.Enabled(f.sandbox.RecapEnabled) {
		t.Fatal("owner command did not enable recap", sandboxes.writes)
	}
	postTwo := postOne
	postTwo.ID = "posted-2"
	w.onPost(room, postTwo)
	if sandboxes.writes != 2 || recap.Enabled(f.sandbox.RecapEnabled) {
		t.Fatal("second command did not disable recap", sandboxes.writes)
	}
	replacement := connectMembershipTestWorker(t, w.service, w.client.base)
	replacement.onPost(replacement.room(room.id), postOne)
	if sandboxes.writes != 2 || recap.Enabled(f.sandbox.RecapEnabled) || len(f.sent) != 0 {
		t.Fatal("replayed post toggled again", sandboxes.writes, f.sent)
	}
	responses := f.messages()
	if responses[len(responses)-2] != "Recap on for this session. The summary appears in the channel header when it is ready." ||
		responses[len(responses)-1] != "Recap off for this session." {
		t.Fatalf("unexpected replies %v", responses)
	}
	sandboxes.webWins = true
	postTwo.ID = "posted-3"
	replacement.onPost(replacement.room(room.id), postTwo)
	replacement.onPost(replacement.room(room.id), postTwo)
	if sandboxes.writes != 3 || !strings.Contains(f.messages()[len(f.messages())-1], "The setting changed elsewhere. Recap off") {
		t.Fatalf("web CAS was overwritten or retried: writes=%d replies=%v", sandboxes.writes, f.messages())
	}
}

func TestChannelHeaderCapsOnlyRecapAtRuneLimit(t *testing.T) {
	base := formatChannelHeader(headerTestSnapshot(), "himalia", credentials.ChannelHeaderFull)
	summary := strings.Repeat("👋", 1400)
	if got, want := prependChannelRecap(base, summary), strings.Repeat("👋", 199)+"…. "+base; got != want {
		t.Fatalf("header did not use the Legacy recap cap: %q", got)
	}
	longBase := strings.Repeat("a", channelHeaderMaxRunes-20)
	if got := prependChannelRecap(longBase, summary); utf8.RuneCountInString(got) != channelHeaderMaxRunes ||
		!strings.HasSuffix(got, "…. "+longBase) {
		t.Fatalf("header changed its metadata or exceeded the cap: %q", got)
	}
}

func TestQueuedFullHeaderCannotDispatchARecapAfterOff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	patches := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/channels/channel":
			_ = json.NewEncoder(w).Encode(channel{ID: "channel"})
		case "/api/v4/channels/channel/patch":
			var body struct{ Header string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			patches <- body.Header
			_ = json.NewEncoder(w).Encode(channel{ID: "channel"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	atDispatch := make(chan struct{})
	release := make(chan struct{})
	presence := &roomPresence{
		client: newClient(server.URL, "token"), channelID: "channel", logger: slog.Default(),
		pacer: delivery.NewPacer(0, nil), wake: make(chan struct{}, 1),
		readHeaderSandbox: func(context.Context, string) (headerSandbox, error) { return headerSandbox{name: "himalia"}, nil },
		checkLink: func(ctx context.Context) error {
			select {
			case <-atDispatch:
			default:
				close(atDispatch)
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	updates := make(chan headerPublication, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		presence.sendHeaders(ctx, updates)
	}()
	defer func() { cancel(); <-done }()
	base := formatChannelHeader(headerTestSnapshot(), "himalia", credentials.ChannelHeaderFull)
	updates <- headerPublication{ctx: ctx, header: channelHeader{generation: 1, text: prependChannelRecap(base, "Obsolete recap")},
		at: time.Now(), summary: "Obsolete recap", sessionID: "sandbox"}
	select {
	case <-atDispatch:
	case <-time.After(time.Second):
		t.Fatal("writer did not attempt queued publication")
	}
	close(release)
	select {
	case got := <-patches:
		t.Fatalf("sent stale header: %s", got)
	case <-presence.wake:
	case <-time.After(time.Second):
		t.Fatal("writer did not request a fresh header")
	}
}

func TestFullHeaderObservesRecapWithoutConversationEvents(t *testing.T) {
	synctest.Test(t, checkFullHeaderObservesRecapWithoutConversationEvents)
}

func checkFullHeaderObservesRecapWithoutConversationEvents(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	patches := make(chan string, 2)
	server := pipeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/channels/channel":
			_ = json.NewEncoder(w).Encode(channel{ID: "channel"})
		case "/api/v4/channels/channel/patch":
			var body struct{ Header *string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Header != nil {
				patches <- *body.Header
			}
			_ = json.NewEncoder(w).Encode(channel{ID: "channel"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	snapshot := headerTestSnapshot()
	snapshot.Status = string(conversation.StatusActive)
	var visible atomic.Bool
	visible.Store(true)
	var policy channelHeaderSetting
	presence := &roomPresence{
		client: pipeClient(server, "token"), channelID: "channel", logger: slog.Default(),
		pacer: delivery.NewPacer(0, nil), wake: make(chan struct{}, 1),
		checkLink:  func(context.Context) error { return nil },
		headerMode: func() channelHeaderPolicy { return policy.current(ctx, credentials.ChannelHeaderFull) },
		observe:    func(context.Context) (conversation.Snapshot, error) { return snapshot, nil },
		readHeaderSandbox: func(context.Context, string) (headerSandbox, error) {
			sandbox := headerSandbox{name: "himalia"}
			if visible.Load() {
				sandbox.recap = "Latest recap"
			}
			return sandbox, nil
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		presence.run(ctx, snapshot)
	}()
	defer func() { cancel(); <-done }()
	base := formatChannelHeader(snapshot, "himalia", credentials.ChannelHeaderFull)
	for _, want := range []string{"Latest recap. " + base, base} {
		select {
		case got := <-patches:
			if got != want {
				t.Fatalf("header=%q, want %q", got, want)
			}
		case <-time.After(2*roomPresenceInterval + time.Second):
			t.Fatal("full header never observed the new summary setting")
		}
		visible.Store(false)
	}
}

func TestFullHeaderRemovesRecapAppliedBeforeLostAcknowledgement(t *testing.T) {
	synctest.Test(t, checkFullHeaderRemovesRecapAppliedBeforeLostAcknowledgement)
}

func checkFullHeaderRemovesRecapAppliedBeforeLostAcknowledgement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	snapshot := headerTestSnapshot()
	snapshot.Status = string(conversation.StatusActive)
	const recapText = "Latest recap"
	base := formatChannelHeader(snapshot, "himalia", credentials.ChannelHeaderFull)
	withRecap := prependChannelRecap(base, recapText)
	patches := make(chan string, 3)
	var remote atomic.Value
	remote.Store("")
	var readsWithRecap atomic.Int32
	server := pipeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/channels/channel":
			header := remote.Load().(string)
			if header == withRecap {
				readsWithRecap.Add(1)
			}
			_ = json.NewEncoder(w).Encode(channel{ID: "channel", Header: header})
		case "/api/v4/channels/channel/patch":
			var body struct{ Header *string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if body.Header == nil {
				return
			}
			remote.Store(*body.Header)
			select {
			case patches <- *body.Header:
			case <-ctx.Done():
				return
			}
			if *body.Header == withRecap {
				// Apply the write without sending its response headers.
				<-r.Context().Done()
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var visible atomic.Bool
	readSandbox := func(context.Context, string) (headerSandbox, error) {
		sandbox := headerSandbox{name: "himalia"}
		if visible.Load() {
			sandbox.recap = recapText
		}
		return sandbox, nil
	}
	stopRecapDispatch := make(chan context.CancelFunc, 1)
	var policy channelHeaderSetting
	presence := &roomPresence{
		client: pipeClient(server, "token"), channelID: "channel", logger: slog.Default(),
		pacer: delivery.NewPacer(0, nil), wake: make(chan struct{}, 1),
		checkLink:         func(context.Context) error { return nil },
		headerMode:        func() channelHeaderPolicy { return policy.current(ctx, credentials.ChannelHeaderFull) },
		observe:           func(context.Context) (conversation.Snapshot, error) { return snapshot, nil },
		readHeaderSandbox: readSandbox,
		beginSummaryDispatch: func(parent context.Context, id, expected string) (context.Context, func(), error) {
			if current, _ := readSandbox(parent, id); current.recap != expected {
				return nil, nil, nil
			}
			request, stop := context.WithCancel(parent)
			if expected == recapText {
				stopRecapDispatch <- stop
			}
			return request, stop, nil
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		presence.run(ctx, snapshot)
	}()
	defer func() { cancel(); <-done }()
	wantPatch := func(want string) {
		t.Helper()
		select {
		case header := <-patches:
			if header != want {
				t.Fatalf("header=%q, want %q", header, want)
			}
		case <-time.After(2*roomPresenceInterval + time.Second):
			t.Fatalf("no PATCH for %q, remote header is %q", want, remote.Load())
		}
	}
	wantPatch(base)
	visible.Store(true)
	wantPatch(withRecap)
	visible.Store(false)
	(<-stopRecapDispatch)()
	wantPatch(base)
	if got := readsWithRecap.Load(); got == 0 || remote.Load() != base {
		t.Fatalf("expected a remote check before restoring the base header, reads=%d header=%q", got, remote.Load())
	}
}

func TestRecapIsPublishedOnlyForFullChannelHeader(t *testing.T) {
	snapshot := headerTestSnapshot()
	presence := &roomPresence{readHeaderSandbox: func(context.Context, string) (headerSandbox, error) {
		return headerSandbox{name: "himalia", recap: "Full only"}, nil
	}}
	updates := make(chan headerPublication, 1)
	for _, mode := range []credentials.ChannelHeaderMode{credentials.ChannelHeaderWithoutContext, credentials.ChannelHeaderOff} {
		presence.publishHeader(updates, channelHeaderPolicy{ctx: t.Context(), mode: mode}, snapshot, time.Now())
		if publication := <-updates; publication.sessionID != "" || publication.header.text != formatChannelHeader(snapshot, "himalia", mode) {
			t.Fatalf("%s header was affected by recap: %+v", mode, publication.header)
		}
	}
}

func TestChannelHeaderUsesTaskDescriptionAndSandboxName(t *testing.T) {
	f, w, _ := newRoomSettingsFixture(t, true)
	f.sandbox = session.Record{
		ID:              "sandbox-hash",
		DisplayIdentity: &session.DisplayIdentity{Name: "himalia"},
		TaskDescription: "Review   the changes!",
		Recap:           &recap.Record{Summary: "Do not publish this generated recap"},
	}
	w.service.deps.Sandboxes = roomFixtureSandboxes{f}
	presence := &roomPresence{readHeaderSandbox: w.sessionHeader}
	snapshot := headerTestSnapshot()
	snapshot.SessionID = f.sandbox.ID
	updates := make(chan headerPublication, 1)
	policy := channelHeaderPolicy{ctx: t.Context(), mode: credentials.ChannelHeaderFull}
	presence.publishHeader(updates, policy, snapshot, time.Now())
	update := <-updates
	want := "Review the changes. " + formatChannelHeader(snapshot, "himalia", credentials.ChannelHeaderFull)
	if update.header.text != want || update.sessionID != f.sandbox.ID || update.summary != "" {
		t.Fatalf("task header = %+v, want %s and no recap", update, want)
	}
}
