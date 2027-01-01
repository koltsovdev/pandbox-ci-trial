package installation

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestAcquireRejectsSecondManager(t *testing.T) {
	repository := &managerRepository{acquire: false}
	manager, err := Acquire(context.Background(), repository, discardLogger())
	if manager != nil || err != ErrAlreadyRunning {
		t.Fatalf("Acquire = %#v, %v, want ErrAlreadyRunning", manager, err)
	}
}

func TestCloseReleasesExactManagerLock(t *testing.T) {
	repository := &managerRepository{acquire: true}
	manager, err := Acquire(context.Background(), repository, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	holderID := manager.holderID
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if repository.released != holderID || len(holderID) != 32 {
		t.Fatalf("released holder = %q, want %q", repository.released, holderID)
	}
}

func TestLostManagerLockCancelsRuntimeContext(t *testing.T) {
	workCtx, cancelWork := context.WithCancel(context.Background())
	mutationCtx, cancelMutation := context.WithCancel(context.Background())
	leaseCtx, cancelLease := context.WithCancel(context.Background())
	manager := &Manager{
		installationID: "0123456789abcdef0123456789abcdef",
		holderID:       "11111111111111111111111111111111",
		repository:     &managerRepository{renew: false},
		logger:         discardLogger(),
		workCtx:        workCtx,
		cancelWork:     cancelWork,
		mutationCtx:    mutationCtx,
		cancelMutation: cancelMutation,
		leaseCtx:       leaseCtx,
		cancelLease:    cancelLease,
		leaseTTL:       leaseTTL,
		renewInterval:  renewInterval,
	}
	if manager.renewOnce() {
		t.Fatal("renewOnce succeeded after lock loss")
	}
	select {
	case <-manager.Context().Done():
	default:
		t.Fatal("manager context remains active after lock loss")
	}
	select {
	case <-manager.MutationContext().Done():
	default:
		t.Fatal("mutation context remains active after lock loss")
	}
	if manager.Err() == nil {
		t.Fatal("manager lock loss was not retained")
	}
}

func TestProcessShutdownKeepsLeaseAndMutationGuardUntilClose(t *testing.T) {
	parent, stop := context.WithCancel(context.Background())
	repository := &managerRepository{acquire: true}
	manager, err := Acquire(parent, repository, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	stop()
	select {
	case <-manager.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("work context was not canceled")
	}
	select {
	case <-manager.MutationContext().Done():
		t.Fatal("mutation guard ended before cleanup completed")
	default:
	}
	if !manager.renewOnce() {
		t.Fatal("lease was not renewable during shutdown cleanup")
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownCleanupRetainsShortLeaseAgainstSecondManager(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repository := &expiringManagerRepository{}
		parent, stop := context.WithCancel(context.Background())
		const testTTL = time.Second
		const testRenewal = 50 * time.Millisecond
		manager, err := acquireWithTiming(parent, repository, discardLogger(), testTTL, testRenewal)
		if err != nil {
			t.Fatal(err)
		}
		stop()
		// Cross the original expiry and check between renewal ticks.
		time.Sleep(testTTL + testRenewal/2)
		if manager.MutationContext().Err() != nil {
			t.Fatal("mutation guard ended during cleanup")
		}
		contender, err := acquireWithTiming(context.Background(), repository, discardLogger(), testTTL, testRenewal)
		if contender != nil || !errors.Is(err, ErrAlreadyRunning) {
			t.Fatalf("second manager during cleanup = %#v, %v", contender, err)
		}
		if err := manager.Close(); err != nil {
			t.Fatal(err)
		}
		contender, err = acquireWithTiming(context.Background(), repository, discardLogger(), testTTL, testRenewal)
		if err != nil {
			t.Fatalf("manager after completed cleanup: %v", err)
		}
		if err := contender.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRenewRejectsLeaseExpiredOnRepositoryClock(t *testing.T) {
	serverNow := time.Date(2026, time.September, 4, 12, 0, 0, 0, time.UTC)
	repository := &expiringManagerRepository{now: func() time.Time { return serverNow }}
	manager, err := acquireWithTiming(context.Background(), repository, discardLogger(), 30*time.Second, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Model a process that wakes up after a long pause. No scheduled ticker time
	// reaches the repository; expiry is evaluated against its own current clock.
	serverNow = serverNow.Add(45 * time.Second)
	if manager.renewOnce() {
		t.Fatal("renewOnce succeeded after the repository-side lease expiry")
	}
	manager.cancelLease()
	<-manager.done
}

func TestExpiredManagerIsFencedBeforeDelayedRenewalCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ttl = 80 * time.Millisecond
		const renewal = 20 * time.Millisecond
		// The local guard starts before the repository grants the lease.
		// Make the gap observable even with a virtual clock.
		const grantDelay = time.Millisecond
		delayFirstGrant := sync.OnceFunc(func() { time.Sleep(grantDelay) })
		repository := &expiringManagerRepository{
			now: func() time.Time {
				delayFirstGrant()
				return time.Now()
			},
			renewStarted: make(chan struct{}),
			renewRelease: make(chan struct{}),
		}
		release := sync.OnceFunc(func() { close(repository.renewRelease) })
		defer release()
		acquire := func() (*Manager, error) {
			return acquireWithTiming(context.Background(), repository, discardLogger(), ttl, renewal)
		}
		start := time.Now()
		manager, err := acquire()
		if err != nil {
			t.Fatal(err)
		}
		<-repository.renewStarted
		<-manager.MutationContext().Done()
		if elapsed := time.Since(start); elapsed != ttl {
			t.Fatalf("local guard expired after %v, want %v", elapsed, ttl)
		}
		if err := manager.MutationContext().Err(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired manager mutation error = %v, want DeadlineExceeded", err)
		}
		if contender, err := acquire(); contender != nil || !errors.Is(err, ErrAlreadyRunning) {
			t.Fatalf("contender before repository expiry = %#v, %v", contender, err)
		}
		time.Sleep(grantDelay)
		contender, err := acquire()
		if err != nil {
			t.Fatalf("contender could not acquire expired lease: %v", err)
		}

		// Let the delayed RPC finish before Close can cancel either manager.
		release()
		<-manager.done
		if manager.Err() == nil || !errors.Is(manager.MutationContext().Err(), context.DeadlineExceeded) {
			t.Fatal("delayed renewal did not leave the expired manager fenced")
		}
		if err := manager.Close(); err != nil {
			t.Fatal(err)
		}
		if !contender.renewOnce() {
			t.Fatal("new holder lost its lease after the old manager closed")
		}
		if err := contender.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type managerRepository struct {
	acquire  bool
	renew    bool
	released string
	revision uint64
}

type expiringManagerRepository struct {
	mu           sync.Mutex
	holder       string
	expires      time.Time
	now          func() time.Time
	renewStarted chan struct{}
	renewRelease chan struct{}
	renewOnce    sync.Once
	revision     uint64
}

func (*expiringManagerRepository) InstallationID(context.Context) (string, error) {
	return "0123456789abcdef0123456789abcdef", nil
}
func (r *expiringManagerRepository) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}
func (r *expiringManagerRepository) AcquireManagerLock(_ context.Context, holder string, ttl time.Duration) (LeaseGrant, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.currentTime()
	if r.holder != "" && r.holder != holder && r.expires.After(now) {
		return LeaseGrant{}, false, nil
	}
	r.holder, r.expires = holder, now.Add(ttl)
	r.revision++
	return LeaseGrant{Generation: 1, Revision: r.revision, ValidFor: ttl}, true, nil
}
func (r *expiringManagerRepository) RenewManagerLock(_ context.Context, holder string, ttl time.Duration) (LeaseGrant, bool, error) {
	if r.renewStarted != nil {
		r.renewOnce.Do(func() { close(r.renewStarted) })
		<-r.renewRelease
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.currentTime()
	if r.holder != holder || !r.expires.After(now) {
		return LeaseGrant{}, false, nil
	}
	r.expires = now.Add(ttl)
	r.revision++
	return LeaseGrant{Generation: 1, Revision: r.revision, ValidFor: ttl}, true, nil
}
func (r *expiringManagerRepository) ReleaseManagerLock(_ context.Context, holder string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.holder == holder {
		r.holder, r.expires = "", time.Time{}
	}
	return nil
}

func (*managerRepository) InstallationID(context.Context) (string, error) {
	return "0123456789abcdef0123456789abcdef", nil
}
func (r *managerRepository) AcquireManagerLock(_ context.Context, _ string, ttl time.Duration) (LeaseGrant, bool, error) {
	r.revision++
	return LeaseGrant{Generation: 1, Revision: r.revision, ValidFor: ttl}, r.acquire, nil
}
func (r *managerRepository) RenewManagerLock(_ context.Context, _ string, ttl time.Duration) (LeaseGrant, bool, error) {
	r.revision++
	return LeaseGrant{Generation: 1, Revision: r.revision, ValidFor: ttl}, r.renew || r.acquire, nil
}
func (r *managerRepository) ReleaseManagerLock(_ context.Context, holderID string) error {
	r.released = holderID
	return nil
}
