package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/execution"
)

func headerTestSnapshot() conversation.Snapshot {
	claudeLimit, claudePercent := int64(400000), int64(25)
	codexLimit, codexPercent := int64(258400), int64(0)
	return conversation.Snapshot{ID: "room", SessionID: "sandbox", Status: "active", Participants: []conversation.ParticipantSnapshot{
		{Role: conversation.Peer, Agent: conversation.AgentSpec{Kind: agents.Codex, Model: "gpt-6.2-sol", Effort: "high"},
			Process: &conversation.ProcessInfo{CLIVersion: "codex-cli 0.171.0"},
			Selection: &conversation.RunningSelection{
				Selection: conversation.Selection{Model: "gpt-6.2-sol", Effort: "high", ServiceTier: conversation.ServiceTierFast},
				Confirmed: []string{"model", "effort"},
			},
			Context: &execution.ClaudeContext{Model: "gpt-6.2-sol", Used: 42, Limit: &codexLimit, Percentage: &codexPercent}},
		{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: agents.Claude, Model: "claude-opus-5-5", Effort: "max"},
			Process: &conversation.ProcessInfo{CLIVersion: "Claude Code v2.1.330"},
			Context: &execution.ClaudeContext{Model: "claude-opus-5-5", Used: 100000, Limit: &claudeLimit, Percentage: &claudePercent}},
	}}
}

func TestChannelHeaderFormat(t *testing.T) {
	const name = "himalia"
	const codex = "v0.171.0 · GPT-6.2 Sol · High · ⚡ Fast · 0% · 42 / 258.4k"
	const claude = "Claude Code v2.1.330 · Opus 5.5 · Max · 25% · 100k / 400k"
	const recap = "  Check\u00a0 access  to\n the project！？ "
	for _, tc := range []struct {
		name, technical string
		roles           []conversation.ParticipantSnapshot
	}{
		{"solo Codex", codex, func() []conversation.ParticipantSnapshot {
			p := headerTestSnapshot().Participants[0]
			p.Role = conversation.Primary
			return []conversation.ParticipantSnapshot{p}
		}()},
		{"solo Claude", claude, headerTestSnapshot().Participants[1:]},
		{"pair", "Primary " + claude + " | Peer " + codex, headerTestSnapshot().Participants},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := headerTestSnapshot()
			snapshot.Participants = tc.roles
			want := tc.technical + " · " + name
			got := formatChannelHeader(snapshot, name, credentials.ChannelHeaderFull)
			if got != want {
				t.Fatalf("header = %q, want %q", got, want)
			}
			if got := prependChannelRecap(got, recap); got != "Check access to the project. "+want {
				t.Fatalf("header with recap = %q", got)
			}
		})
	}
	snapshot := headerTestSnapshot()
	want := "Primary Claude Code v2.1.330 · Opus 5.5 · Max | Peer v0.171.0 · GPT-6.2 Sol · High · ⚡ Fast · himalia"
	if got := formatChannelHeader(snapshot, name, credentials.ChannelHeaderWithoutContext); got != want {
		t.Fatalf("header without context = %q, want %q", got, want)
	}
	if got := formatChannelHeader(snapshot, name, credentials.ChannelHeaderOff); got != "" {
		t.Fatalf("disabled header = %q", got)
	}
	snapshot.Participants[0].Selection.Model = "gpt-6.2-astra"
	snapshot.Participants[1].Context.Limit = nil
	if got := formatChannelHeader(snapshot, name, credentials.ChannelHeaderFull); strings.Contains(got, "%") || !strings.Contains(got, "GPT-6.2 Astra") {
		t.Fatalf("stale model or unknown context reached header: %s", got)
	}
	snapshot.Participants = snapshot.Participants[1:]
	snapshot.Participants[0].Process = nil
	if got := formatChannelHeader(snapshot, "", credentials.ChannelHeaderWithoutContext); got != "Opus 5.5 · Max" {
		t.Fatalf("solo without a process or name: %s", got)
	}
	snapshot.Participants[0].Selection = &conversation.RunningSelection{Confirmed: []string{"model", "effort"}}
	if got := formatChannelHeader(snapshot, name, credentials.ChannelHeaderFull); got != "model none · effort none · himalia" {
		t.Fatalf("confirmed unset selection: %s", got)
	}
}

func TestWithoutContextUpdatesSelectionWithoutContextWrites(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(channel{ID: "channel"})
	}))
	defer server.Close()
	snapshot := headerTestSnapshot()
	snapshot.Participants = snapshot.Participants[:1]
	snapshot.Participants[0].Role = conversation.Primary
	snapshot.Participants[0].Selection = nil
	presence := &roomPresence{readHeaderSandbox: func(context.Context, string) (headerSandbox, error) {
		return headerSandbox{name: "himalia"}, nil
	}}
	updates := make(chan headerPublication, 1)
	policy := channelHeaderPolicy{ctx: t.Context(), mode: credentials.ChannelHeaderWithoutContext, generation: 1}
	var writes []string
	writer := channelHeaderWriter{client: newClient(server.URL, "token"), channelID: "channel", patch: func(_ context.Context, text string) error {
		writes = append(writes, text)
		return nil
	}}
	now := time.Now()
	publish := func() {
		presence.publishHeader(updates, policy, snapshot, now)
		if err := writer.send(t.Context(), now, (<-updates).header); err != nil {
			t.Fatal(err)
		}
		now = now.Add(channelHeaderInterval)
	}
	publish()
	participant := &snapshot.Participants[0]
	participant.Context.Used = 50000
	publish()
	participant.Selection = &conversation.RunningSelection{
		Selection: conversation.Selection{Model: participant.Agent.Model, Effort: participant.Agent.Effort},
		Confirmed: []string{"model", "effort"},
	}
	publish()
	participant.Context.Used = 10000
	publish()
	participant.Selection.Effort = "low"
	publish()
	want := []string{
		"v0.171.0 · GPT-6.2 Sol · High · himalia",
		"v0.171.0 · GPT-6.2 Sol · Low · himalia",
	}
	if !slices.Equal(writes, want) {
		t.Fatalf("headers = %q, want %q", writes, want)
	}
}

func TestChannelHeaderWriterDedupAndBackoff(t *testing.T) {
	var lock sync.Mutex
	remoteHeader := "first"
	var writes []string
	var reads int
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/v4/channels/channel":
			reads++
			json.NewEncoder(out).Encode(channel{ID: "channel", Header: remoteHeader})
		case req.Method == http.MethodPut && req.URL.Path == "/api/v4/channels/channel/patch":
			var patch map[string]string
			if err := json.NewDecoder(req.Body).Decode(&patch); err != nil || len(patch) != 1 || patch["header"] == "" {
				t.Errorf("invalid header patch %v: %v", patch, err)
			}
			writes = append(writes, patch["header"])
			switch patch["header"] {
			case "rate limited":
				out.Header().Set("Retry-After", "10")
				out.WriteHeader(http.StatusTooManyRequests)
			case "ack lost":
				remoteHeader = patch["header"]
				out.WriteHeader(http.StatusInternalServerError)
			case "forbidden":
				out.WriteHeader(http.StatusForbidden)
			default:
				remoteHeader = patch["header"]
			}
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	defer server.Close()
	now := time.Now()
	bot := newClient(server.URL, "bot-token")
	writer := channelHeaderWriter{client: bot, channelID: "channel", patch: func(ctx context.Context, text string) error {
		return bot.patchChannelHeader(ctx, "channel", text)
	}}
	send := func(seconds int, generation uint64, desired string) error {
		t.Helper()
		return writer.send(t.Context(), now.Add(time.Duration(seconds)*time.Second), channelHeader{generation, desired})
	}
	for _, test := range []struct {
		seconds    int
		generation uint64
		text       string
		status     statusError
	}{
		{0, 1, "", 0}, {0, 2, "first", 0}, {1, 2, "superseded", 0},
		{2, 2, "latest", 0}, {4, 2, "latest", 0},
		{4, 2, "rate limited", http.StatusTooManyRequests}, {13, 2, "ack lost", 0},
		{14, 2, "ack lost", http.StatusInternalServerError}, {16, 2, "ack lost", 0},
		{18, 2, "forbidden", http.StatusForbidden}, {80, 2, "no permission", 0},
		{81, 3, "", 0}, {82, 4, "enabled again", 0},
	} {
		err := send(test.seconds, test.generation, test.text)
		if test.status == 0 && err != nil || test.status != 0 && !errors.Is(err, test.status) {
			t.Errorf("%q at %ds: %v, want %v", test.text, test.seconds, err, test.status)
		}
	}
	lock.Lock()
	defer lock.Unlock()
	if want := []string{"first", "latest", "rate limited", "ack lost", "forbidden", "enabled again"}; !slices.Equal(writes, want) || reads != 3 {
		t.Fatalf("writer remote reads=%d writes=%v, want 3 reads and %v", reads, writes, want)
	}
}

func TestCloseClearsOnlyCurrentAppWrittenHeader(t *testing.T) {
	for _, tc := range []struct {
		name, remote, generation string
		restored                 bool
		mode                     credentials.ChannelHeaderMode
		clears                   int
	}{
		{"confirmed header", "app header", "existing-link", false, credentials.ChannelHeaderFull, 1},
		{"restored writer with matching header", "restored header", "existing-link", true, credentials.ChannelHeaderFull, 1},
		{"manual replacement", "manual header", "existing-link", false, credentials.ChannelHeaderFull, 0},
		{"off", "app header", "existing-link", false, credentials.ChannelHeaderOff, 0},
		{"previous link generation", "app header", "old-link", false, credentials.ChannelHeaderFull, 0},
		{"no confirmed write", "app header", "", false, credentials.ChannelHeaderFull, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, true)
			link := f.link.link
			var calls, reasserts, clears atomic.Int32
			var receipt atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				switch req.URL.Path {
				case "/api/v4/channels/channel":
					_ = json.NewEncoder(out).Encode(channel{ID: "channel", Type: "O", Header: tc.remote})
				case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/channel/members/new-owner":
				case "/api/v4/channels/channel/patch":
					var body struct{ Header *string }
					if err := json.NewDecoder(req.Body).Decode(&body); req.Method != http.MethodPut ||
						err != nil || body.Header == nil {
						t.Error("expected a request setting only the header")
						return
					}
					if tc.restored && *body.Header == tc.remote {
						reasserts.Add(1)
						return
					}
					if *body.Header != "" {
						t.Error("expected a PATCH clearing only the header")
					}
					if _, err := f.link.MattermostLink(req.Context(), link.Instance, link.ChannelID); err != nil {
						t.Errorf("header cleared after unlink: %v", err)
					}
					clears.Add(1)
				default:
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					http.NotFound(out, req)
				}
			}))
			defer server.Close()
			w.client = newClient(server.URL, "bot-token")
			w.config.ChannelHeaderMode = tc.mode
			if tc.restored {
				policy := w.channelHeader.current(w.ctx, tc.mode)
				presence := w.newRoomPresence(nil, roomCheckpoints{store: &f.link, link: link}, tc.generation)
				presence.headerWritten = func(header string) {
					r.writtenHeader.Store(&writtenChannelHeader{link: link, generation: tc.generation, text: header})
					receipt.Store(header)
				}
				writerCtx, stop := context.WithCancel(t.Context())
				defer stop()
				done := make(chan struct{})
				r.presence = &linkedRoomPresence{cancel: stop, done: done}
				updates := make(chan headerPublication, 1)
				updates <- headerPublication{ctx: policy.ctx, at: time.Now(), header: channelHeader{generation: policy.generation, text: tc.remote}}
				go func() {
					defer close(done)
					presence.sendHeaders(writerCtx, updates)
				}()
				deadline := time.Now().Add(3 * time.Second)
				for receipt.Load() == nil && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if receipt.Load() != tc.remote || reasserts.Load() != 1 {
					t.Fatal("the restored writer did not confirm the matching header")
				}
			} else if tc.generation != "" {
				r.writtenHeader.Store(&writtenChannelHeader{link: link, generation: tc.generation, text: "app header"})
			}
			r.mu.Lock()
			err := w.unlinkClosedRoom(t.Context(), r, link, "existing-link")
			r.mu.Unlock()
			if err != nil || int(clears.Load()) != tc.clears || r.writtenHeader.Load() != nil {
				t.Fatalf("close = %v, clears = %d, want %d", err, clears.Load(), tc.clears)
			}
			// The independent indicator still checks for cc_session support.
			// Off leaves that single read and sends no header request.
			if tc.mode == credentials.ChannelHeaderOff && calls.Load() != 1 {
				t.Fatalf("Off mode made %d requests, want only the indicator capability read", calls.Load())
			}
		})
	}
}
