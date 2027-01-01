package workspace

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/session"
)

// A stream that ended before it was admitted does not replace the
// device's live one.
func TestCanceledMobileSubscriptionLeavesTheLiveStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, standWorkspace())
		live := s.mustSubscribe("device")
		available(t, live)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := s.manager.SubscribeMobile(canceled, "owner", "device"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled subscription: %v", err)
		}
		select {
		case <-live.Evicted():
			t.Fatal("a canceled subscription replaced the live stream")
		default:
		}
		if s.manager.Stats().Connections != 1 {
			t.Fatalf("connections = %d", s.manager.Stats().Connections)
		}
	})
}

// Closing the last stream while another subscription is entering keeps
// the projection: a third subscription joins it without a reload.
func TestClosingTheLastStreamWhileAnotherEntersKeepsTheProjection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		old := s.mustSubscribe("device")
		s.manager.mu.Lock()
		owner := s.manager.owners["owner"]
		// A subscription between its entry and its admission.
		owner.bootstrapping++
		owner.mobileBootstrapping++
		s.manager.mu.Unlock()
		old.Close()
		s.manager.mu.Lock()
		detached := !owner.detached.IsZero()
		s.manager.mu.Unlock()
		if detached {
			t.Fatal("the projection was detached while a subscription was entering")
		}
		loads := source.readCount("sessions")
		third := s.mustSubscribe("other")
		if s.manager.owners["owner"] != owner || source.readCount("sessions") != loads {
			t.Fatal("the entering subscription's projection was replaced and reloaded")
		}
		if frames := available(t, third); len(frames) == 0 || frames[0].Type != "snapshot.begin" {
			t.Fatal("the third stream received no snapshot")
		}
		s.manager.mu.Lock()
		owner.bootstrapping--
		owner.mobileBootstrapping--
		s.manager.mu.Unlock()
	})
}

// A subscription counts itself on the projection it entered, also when
// it is admitted to another one.
func TestSubscriptionUncountsTheProjectionItEntered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		s.hold("sessions")
		done := make(chan error, 1)
		go func() {
			_, err := s.manager.SubscribeMobile(t.Context(), "owner", "device")
			done <- err
		}()
		s.settle()
		// The entered projection is replaced by a loaded one, and its load
		// answers its waiter, which then joins the replacement.
		s.manager.mu.Lock()
		entered := s.manager.owners["owner"]
		delete(s.manager.owners, "owner")
		replacement := s.manager.ensureOwnerLocked("owner")
		replacement.loaded = true
		close(entered.load.done)
		s.manager.mu.Unlock()
		if err := <-done; err != nil {
			t.Fatalf("subscription: %v", err)
		}
		s.manager.mu.Lock()
		defer s.manager.mu.Unlock()
		if replacement.bootstrapping != 0 || replacement.mobileBootstrapping != 0 || replacement.mobileClients != 1 {
			t.Fatalf("replacement counts %d/%d, clients %d", replacement.bootstrapping, replacement.mobileBootstrapping, replacement.mobileClients)
		}
		if entered.bootstrapping != 1 {
			t.Fatalf("entered projection count = %d", entered.bootstrapping)
		}
		s.source.change(func(source *standSource) { delete(source.held, "sessions") })
	})
}

// A closed channel still yields its buffer: a replaced device stream
// delivers none of it, even to a writer already waiting on the queue.
func TestReplacedStreamDeliversNoBufferedFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		old := s.mustSubscribe("device")
		available(t, old)
		source.change(func(source *standSource) { source.sessions[0].Title = "Buffered" })
		s.manager.Invalidate("owner")
		s.flush()
		s.mustSubscribe("device")
		frame, ok := <-old.queue
		if !ok {
			t.Fatal("the stand left nothing in the old queue")
		}
		if _, err := old.takeQueuedFrame(frame, ok); err == nil {
			t.Fatal("a buffered frame of the replaced stream was delivered")
		}
	})
}

// The audience is checked on the label the frame left its source with,
// before a lazy mobile frame is encoded.
func TestAudienceIsCheckedBeforeALazyFrameIsEncoded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, standWorkspace())
		device := s.mustSubscribe("device")
		available(t, device)
		device.enqueueLocked(Frame{Type: "heartbeat", audience: audienceWeb, mobileClock: true}, 2<<20)
		if _, err := device.NextFrame(t.Context()); !errors.Is(err, ErrAudience) {
			t.Fatalf("a web-labelled lazy frame: %v", err)
		}
	})
}

// The size of an ordinary card as it is sent.
func TestOrdinaryMobileCardSize(t *testing.T) {
	working, at := true, mobileExampleTime(9, 10)
	resource, ok := sessionCardResource(mobileview.NewSessionBase(mobileExampleRecord()), mobileview.SessionLive{Mode: SessionModePair, LastActivityAt: &at, Working: &working,
		Observation: &mobileview.Observation{State: "observed", PendingBoundary: "provider_tool_pending", PendingSince: &at}})
	if !ok {
		t.Fatal("no resource")
	}
	frame, err := encodeMobileUpsert(1234, resource)
	if err != nil {
		t.Fatal(err)
	}
	interactive, _ := sessionCardResource(mobileview.NewSessionBase(session.Record{ID: "session-2b91", Title: "Shell", Status: session.StateReady,
		RuntimeReachable: true, CreatedAt: at, UpdatedAt: at}), mobileview.SessionLive{Mode: SessionModeSolo})
	small, _ := encodeMobileUpsert(1234, interactive)
	t.Logf("ordinary session frames: headless working %d bytes, interactive %d bytes", len(frame.Payload), len(small.Payload))
	if len(frame.Payload) > 2<<10 || strings.Contains(string(frame.Payload), "\n") {
		t.Fatalf("ordinary card frame %d bytes", len(frame.Payload))
	}
}

// A failed last bootstrap detaches the projection the way Close does:
// nothing of the refresh it was waiting for is left on it.
func TestFailedLastBootstrapDropsThePendingRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		s.hold("sessions")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := s.manager.SubscribeMobile(ctx, "owner", "device")
			done <- err
		}()
		s.settle()
		s.manager.Invalidate("owner")
		s.manager.mu.Lock()
		owner := s.manager.owners["owner"]
		if owner.pending == nil || owner.flushAt.IsZero() {
			s.manager.mu.Unlock()
			t.Fatal("the stand left no pending refresh on the entering projection")
		}
		s.manager.mu.Unlock()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("subscription: %v", err)
		}
		s.manager.mu.Lock()
		detached, pending, flushAt, dirty := !owner.detached.IsZero(), owner.pending, owner.flushAt, owner.dirty
		s.manager.mu.Unlock()
		if !detached || pending != nil || !flushAt.IsZero() || dirty {
			t.Fatalf("detached %v, pending %v, flushAt %v, dirty %v", detached, pending, flushAt, dirty)
		}
		source.change(func(source *standSource) { delete(source.held, "sessions") })
	})
}
