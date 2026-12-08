package gelftransport

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// CI-GRAYLOG-DELIVERY-EAGAIN (1255 B5): the sender retires an acknowledged
// record under the installation lease, including a directory sync that can
// outlast the contention window on a loaded host. The append of the same
// outbox must wait for that retirement within its producer budget instead of
// refusing durable acceptance with EAGAIN.
func TestAppendWaitsForItsOwnSendersRetirement(t *testing.T) {
	o := &Outbox{dir: t.TempDir(), namespace: "test", limit: InstallationOutboxBytes, ctx: t.Context()}
	retiring, release := make(chan struct{}), make(chan struct{})
	retired := make(chan error, 1)
	go func() {
		retired <- o.locked(func() error { close(retiring); <-release; return nil })
	}()
	<-retiring
	appended := make(chan error, 1)
	go func() { appended <- o.locked(func() error { return nil }) }()
	select {
	case err := <-appended:
		t.Fatalf("append gave up while its own sender held the lease: %v", err)
	case <-time.After(2 * leaseContentionWindow):
	}
	close(release)
	if err := <-retired; err != nil {
		t.Fatal(err)
	}
	if err := <-appended; err != nil {
		t.Fatalf("append after the retirement: %v", err)
	}
}

// Another process keeps the bounded contention window.
func TestAppendStillRefusesALeaseHeldByAnotherProcess(t *testing.T) {
	dir := t.TempDir()
	fd, err := unix.Open(filepath.Join(dir, "lease"), unix.O_CREAT|unix.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	o := &Outbox{dir: dir, namespace: "test", limit: InstallationOutboxBytes, ctx: t.Context()}
	started := time.Now()
	if err := o.locked(func() error { return nil }); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("foreign lease = %v", err)
	}
	if waited := time.Since(started); waited < leaseContentionWindow {
		t.Fatalf("refused after %v, before the contention window", waited)
	}
}
