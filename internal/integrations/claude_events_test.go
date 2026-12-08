package integrations

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type claudeEventRuntime struct {
	*claudePublisherFixture
	mu                 sync.Mutex
	publications       []time.Time
	failedPublications int
	reads              []string
	failure            string
}

func (r *claudeEventRuntime) PublishClaudeAuth(ctx context.Context, image, owner string, revision int64, token []byte, settings appRuntime.ClaudeContextSettings) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publications = append(r.publications, time.Now())
	if r.failedPublications > 0 {
		r.failedPublications--
		return errors.New("delivery unavailable")
	}
	return r.claudePublisherFixture.PublishClaudeAuth(ctx, image, owner, revision, token, settings)
}
func (r *claudeEventRuntime) RunReadOnly(_ context.Context, sandbox appRuntime.Sandbox, _ appRuntime.RunRequest) (appRuntime.RunResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads = append(r.reads, sandbox.ContainerID)
	return appRuntime.RunResult{Stdout: []byte(r.failure)}, nil
}
func (f *claudeWorkspaceFixture) SessionByID(ctx context.Context, id string) (session.Record, error) {
	return f.SessionByIdempotencyKey(ctx, id)
}

func startClaudeOnly(s *Service) { s.wg.Add(1); go s.runClaudeCoordinator() }

func TestClaudeCoordinatorIdleAndImmediateDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, base, w := newClaudeCheckFixture(t)
		rt := &claudeEventRuntime{claudePublisherFixture: base}
		s.runtime, s.agentRuntime = rt, rt
		s.ConfigureClaude("base", w)
		startClaudeOnly(s)
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if len(rt.reads) != 0 || len(rt.publications) != 0 {
			t.Fatal("idle coordinator performed runtime work")
		}
		if err := s.ConnectClaude(context.Background(), "owner", "rotated"); err != nil {
			t.Fatal(err)
		}
		if rt.token != "rotated" || len(rt.publications) != 1 {
			t.Fatal("save did not deliver synchronously")
		}
		synctest.Wait()
		if err := s.Disconnect(context.Background(), "owner", "claude"); err != nil {
			t.Fatal(err)
		}
		if rt.token != "" || len(rt.publications) != 2 {
			t.Fatal("disconnect did not deliver synchronously")
		}
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(rt.reads) != 0 || len(rt.publications) != 2 {
			t.Fatal("idle delivery repeated")
		}
	})
}

func TestClaudeCoordinatorPublicationBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, base, _ := newClaudeCheckFixture(t)
		rt := &claudeEventRuntime{claudePublisherFixture: base, failedPublications: 4}
		s.runtime, s.agentRuntime = rt, rt
		if err := s.ConnectClaude(context.Background(), "owner", "rotated"); err != nil {
			t.Fatal(err)
		}
		startClaudeOnly(s)
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if rt.token != "rotated" || len(rt.publications) != 5 {
			t.Fatalf("delivery attempts=%d", len(rt.publications))
		}
		// The initial request and queued startup run immediately, then 1s,2s,4s.
		for i, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			if got := rt.publications[i+2].Sub(rt.publications[i+1]); got != want {
				t.Fatalf("retry delay=%v want %v", got, want)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(rt.publications) != 5 {
			t.Fatal("successful publication kept retrying")
		}
	})
}

func TestClaudeFailureEventReadsOnlyAffectedSandboxAndRejectsRevision(t *testing.T) {
	for _, source := range []string{"execution", "terminal"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, base, w := newClaudeCheckFixture(t)
				rt := &claudeEventRuntime{claudePublisherFixture: base, failure: fmt.Sprintf(`{"state":"reconnect_required","revision":1,"time":%d}`, time.Now().UnixMilli())}
				s.runtime, s.agentRuntime = rt, rt
				s.ConfigureClaude("base", w)
				w.records["affected"] = session.Record{ID: "affected", OwnerID: "owner", ContainerID: "affected-container", Status: session.StateReady, RuntimeReachable: true, Tools: []session.Tool{{Name: "claude"}}}
				w.records["neighbor"] = session.Record{ID: "neighbor", OwnerID: "owner", ContainerID: "neighbor-container", Status: session.StateReady, RuntimeReachable: true, Tools: []session.Tool{{Name: "claude"}}}
				startClaudeOnly(s)
				synctest.Wait()
				s.NotifyAgentFailure("owner", "neighbor", "codex")
				s.NotifyAgentFailure("owner", "affected", "claude")
				synctest.Wait()
				status, err := s.claudeStatus(context.Background(), "owner")
				if err != nil || status.State != "reconnect_required" {
					t.Fatalf("status=%+v err=%v", status, err)
				}
				if len(rt.reads) != 1 || rt.reads[0] != "affected-container" {
					t.Fatalf("reads=%v", rt.reads)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if len(rt.reads) != 1 {
					t.Fatal("idle scan repeated")
				}
			})
		})
	}
}

func TestClaudeCheckWaitUsesSessionNotification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, w := newClaudeCheckFixture(t)
		w.records["check"] = session.Record{ID: "check", Status: session.StateProvisioning}
		done := make(chan string, 1)
		go func() {
			_, reason := s.waitClaudeCheck(context.Background(), "owner", claudeCheck{SessionID: "check"}, session.Record{})
			done <- reason
		}()
		synctest.Wait()
		time.Sleep(5 * time.Second)
		w.mu.Lock()
		w.records["check"] = session.Record{ID: "check", Status: session.StateReady, RuntimeReachable: true, Tools: []session.Tool{{Name: "claude"}}}
		w.mu.Unlock()
		// No timer should observe readiness before a lifecycle notification.
		time.Sleep(5 * time.Second)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("wait polled session")
		default:
		}
		s.NotifySessionChange("owner")
		synctest.Wait()
		if reason := <-done; reason != "" {
			t.Fatal(reason)
		}
	})
}

type claudeCleanupFixture struct {
	*claudeWorkspaceFixture
	attempts []time.Time
}

func (f *claudeCleanupFixture) Delete(ctx context.Context, owner, id string, force bool) (session.CloseReport, error) {
	f.attempts = append(f.attempts, time.Now())
	if len(f.attempts) < 4 {
		return session.CloseReport{}, errors.New("cleanup unavailable")
	}
	return f.claudeWorkspaceFixture.Delete(ctx, owner, id, force)
}
func TestClaudeCoordinatorRecoversInterruptedCheckWithBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, w := newClaudeCheckFixture(t)
		cleanup := &claudeCleanupFixture{claudeWorkspaceFixture: w}
		s.ConfigureClaudeChecks(cleanup, w)
		c, record, err := s.loadClaude(context.Background(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		c.Check = &claudeCheck{ID: "interrupted", Revision: c.Revision, Phase: "request", StartedAt: time.Now()}
		w.records["interrupted"] = session.Record{ID: "interrupted", OwnerID: "owner", Status: session.StateReady}
		if err = s.saveClaude(context.Background(), "owner", record, c); err != nil {
			t.Fatal(err)
		}
		startClaudeOnly(s)
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if len(cleanup.attempts) != 4 || w.deleted != 1 {
			t.Fatalf("attempts=%v deleted=%d", cleanup.attempts, w.deleted)
		}
		for i, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			if got := cleanup.attempts[i+1].Sub(cleanup.attempts[i]); got != want {
				t.Fatalf("delay=%v want=%v", got, want)
			}
		}
		c, _, err = s.loadClaude(context.Background(), "owner")
		if err != nil || c.Check != nil || c.Health.Reason != "check_interrupted" {
			t.Fatal("interrupted check not recovered", err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(cleanup.attempts) != 4 {
			t.Fatal("cleanup retry continued after success")
		}
	})
}

func TestClaudeCheckWaitRetains45SecondDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, w := newClaudeCheckFixture(t)
		w.records["check"] = session.Record{ID: "check", Status: session.StateProvisioning}
		started := time.Now()
		_, reason := s.waitClaudeCheck(context.Background(), "owner", claudeCheck{SessionID: "check"}, session.Record{})
		if reason != "sandbox_timeout" || time.Since(started) != 45*time.Second {
			t.Fatal(reason, time.Since(started))
		}
	})
}
