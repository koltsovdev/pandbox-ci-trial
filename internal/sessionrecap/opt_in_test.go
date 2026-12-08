package sessionrecap

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

const peerThread = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

func TestScanSkipsDisabledAndTaskDescriptionBeforeReadingHistory(t *testing.T) {
	off, on := false, true
	for _, test := range []struct {
		name, description string
		flag              *bool
	}{
		{name: "off", flag: &off},
		{name: "legacy task", description: "Review an MR"},
		{name: "explicit opt in with a task", description: "Review an MR", flag: &on},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &conversationRecapRepo{recapRepo: recapRepo{sandbox: session.Record{
				ID: "sandbox", OwnerID: "owner", Status: session.StateReady, RuntimeReachable: true,
				LaunchMode: session.LaunchHeadless, RecapEnabled: test.flag, TaskDescription: test.description,
			}}}
			w := Worker{Repository: repo, readHistory: func(context.Context, session.Record, []string) ([]recap.Source, error) {
				t.Error("ineligible session read history")
				return nil, nil
			}, generateSummary: func(context.Context, session.Record, recap.Source, *recap.Record) (string, error) {
				t.Error("ineligible session generated a recap")
				return "", nil
			}}
			w.Scan(t.Context(), "owner")
			if repo.lookups != 0 {
				t.Fatalf("ineligible session did %d source lookups", repo.lookups)
			}
		})
	}
}

func TestWorkerOnlyReadsAndUpdatesEnabledAgentTabs(t *testing.T) {
	for _, thread := range []string{fixtureThread, peerThread} {
		t.Run(thread, func(t *testing.T) {
			on, off := true, false
			repo := &sharedThreadRepo{recapRepo: recapRepo{sandbox: session.Record{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, RuntimeReachable: true}}}
			repo.tabs = []terminal.Record{
				{ID: "on", RecapEnabled: &on, State: terminal.StateRunning, LaunchKind: "codex", Agent: &terminal.AgentMetadata{Kind: "codex", Binding: fixtureThread}},
				{ID: "off", RecapEnabled: &off, State: terminal.StateRunning, LaunchKind: "codex", Agent: &terminal.AgentMetadata{Kind: "codex", Binding: thread}},
			}
			now := time.Now()
			generations := 0
			w := Worker{Repository: repo, Now: func() time.Time { return now },
				readHistory: func(_ context.Context, _ session.Record, threads []string) ([]recap.Source, error) {
					if !slices.Equal(threads, []string{fixtureThread}) {
						t.Errorf("read source of disabled tab: %v", threads)
					}
					return []recap.Source{{ThreadID: fixtureThread, History: "Work", Completed: 1, LastEvent: now}}, nil
				},
				generateSummary: func(context.Context, session.Record, recap.Source, *recap.Record) (string, error) {
					generations++
					return "Summary", nil
				}}
			w.Scan(t.Context(), "owner")
			if generations != 1 || repo.saves != 1 || repo.tabs[0].Recap == nil || repo.tabs[1].Recap != nil {
				t.Fatalf("generation=%d, saves=%d, tabs=%+v", generations, repo.saves, repo.tabs)
			}
		})
	}
}

type conversationRecapRepo struct {
	recapRepo
	source  recap.ConversationSource
	lookups int
}

func (r *conversationRecapRepo) RecapConversationSource(context.Context, string, string) (recap.ConversationSource, error) {
	r.lookups++
	return r.source, nil
}

func (r *conversationRecapRepo) SaveConversationRecap(ctx context.Context, sandbox session.Record, binding recap.ConversationSource, value *recap.Record) (bool, error) {
	if binding != r.source {
		return false, nil
	}
	return r.recapRepo.SaveSessionRecap(ctx, sandbox, nil, value)
}

func TestPairRecapUsesPrimaryCadenceAndBothHistories(t *testing.T) {
	now := time.Now()
	repo := &conversationRecapRepo{
		recapRepo: recapRepo{sandbox: session.Record{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, RuntimeReachable: true, LaunchMode: session.LaunchHeadless}},
		source:    recap.ConversationSource{ID: "room", Primary: recap.AgentSource{Kind: "claude", Generation: 1}},
	}
	primary := recap.Source{ThreadID: "claude:" + fixtureThread, Completed: 1, History: "Primary history", Revision: "primary-1", LastEvent: now}
	peer := recap.Source{ThreadID: peerThread, Completed: 14, History: "Peer history", Revision: "peer-1", LastEvent: now}
	reads, generations := 0, 0
	peerReadable := true
	w := Worker{Repository: repo, Now: func() time.Time { return now },
		readHistory: func(_ context.Context, _ session.Record, threads []string) ([]recap.Source, error) {
			reads++
			if len(threads) == 1 {
				return []recap.Source{primary}, nil
			}
			if !slices.Equal(threads, []string{primary.ThreadID, peer.ThreadID}) {
				t.Errorf("unexpected participants: %v", threads)
			}
			if !peerReadable {
				return []recap.Source{primary}, nil
			}
			return []recap.Source{peer, primary}, nil
		},
		generateSummary: func(_ context.Context, _ session.Record, source recap.Source, _ *recap.Record) (string, error) {
			generations++
			if source.ThreadID != primary.ThreadID || source.Completed != primary.Completed ||
				(repo.source.Peer.Thread != "" && !strings.Contains(source.History, "Peer history")) {
				t.Errorf("wrong recap source: %+v", source)
			}
			return "One summary", nil
		}}
	w.Scan(t.Context(), "owner")
	if reads != 0 {
		t.Fatal("unconfirmed primary selected a history source")
	}
	repo.source.Primary.Thread = fixtureThread
	w.Scan(t.Context(), "owner")
	if generations != 1 || repo.saves != 1 {
		t.Fatal("solo recap was not generated", generations, repo.saves)
	}
	repo.source.Peer = recap.AgentSource{Kind: "codex", Generation: 1, Thread: peerThread}
	now = now.Add(time.Minute)
	w.Scan(t.Context(), "owner")
	if generations != 1 {
		t.Fatal("first peer advanced primary cadence", generations)
	}
	repo.source.Peer.Generation++
	now = now.Add(time.Minute)
	w.Scan(t.Context(), "owner")
	if generations != 1 {
		t.Fatal("peer restart advanced primary cadence", generations)
	}
	primary.Completed, primary.Revision = 4, "primary-4"
	primary.LastEvent = now
	peerReadable = false
	w.Scan(t.Context(), "owner")
	if generations != 1 || repo.saves != 1 {
		t.Fatal("pair refreshed without its confirmed peer history", generations, repo.saves)
	}
	peerReadable = true
	w.Scan(t.Context(), "owner")
	if generations != 2 || repo.saves != 2 || repo.sandbox.Recap.CadenceBucket != 1 {
		t.Fatal("pair refresh did not follow primary cadence", generations, repo.saves)
	}
	now = now.Add(31 * time.Minute)
	w.Scan(t.Context(), "owner")
	now = now.Add(time.Minute)
	w.Scan(t.Context(), "owner")
	if generations != 3 || repo.saves != 3 {
		t.Fatal("expected one idle refresh for this activity", generations, repo.saves)
	}
	peer.Revision, peer.LastEvent = "peer-activity", now
	now = now.Add(31 * time.Minute)
	w.Scan(t.Context(), "owner")
	if generations != 4 {
		t.Fatal("peer activity did not rearm the idle refresh", generations)
	}
	primary.ThreadID, primary.Completed = "claude:"+peerThread, 1
	repo.source.Primary.Thread = peerThread
	now = now.Add(time.Minute)
	w.Scan(t.Context(), "owner")
	if generations != 5 || repo.sandbox.Recap.CadenceBucket != 0 {
		t.Fatal("new Primary thread did not start a cadence epoch", generations)
	}
}
