package gelftransport

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// CI-GRAYLOG-DELIVERY-EAGAIN: distinguish lease contention from receiver
// failure and prove that refusal never acknowledges or loses a diagnostic.
func TestOutboxContendedLeaseRefusesAcceptanceAndPreservesRetryIdentity(t *testing.T) {
	dir := t.TempDir()
	fd, err := unix.Open(filepath.Join(dir, "lease"), unix.O_CREAT|unix.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer unix.Flock(fd, unix.LOCK_UN)
	o := &Outbox{dir: dir, namespace: "manager", limit: InstallationOutboxBytes, ctx: t.Context()}
	request := appendRequest{id: "contended-event", data: []byte(`{"_event_id":"contended-event","_event":"diagnostic_incident"}`)}
	if err := o.store(request); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("contended lease must refuse durable acceptance: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.gelf"))
	if err != nil || len(files) != 0 {
		t.Fatalf("refused acceptance published a record: %v %v", files, err)
	}
	if err := unix.Flock(fd, unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := o.store(request); err != nil {
			t.Fatal(err)
		}
	}
	files, err = filepath.Glob(filepath.Join(dir, "*.gelf"))
	if err != nil || len(files) != 1 {
		t.Fatalf("retry must retain one event: %v %v", files, err)
	}
	if raw, err := os.ReadFile(files[0]); err != nil || !bytes.Equal(raw, request.data) {
		t.Fatalf("retry changed diagnostic identity or contents: %s %v", raw, err)
	}
}

func TestHTTPReceiptCannotRetireAReplacementLossSummary(t *testing.T) {
	arrived, acknowledge := make(chan struct{}), make(chan struct{})
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-acknowledge
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	o := &Outbox{dir: dir, ctx: ctx, client: receiver.Client(), endpoint: receiver.URL}
	path := filepath.Join(dir, "fixture.gelf")
	if err := os.WriteFile(path, []byte(`{"version":"1.1","short_message":"periodic"}`), 0600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- o.sendOne(ctx, path) }()
	select {
	case <-arrived:
	case <-time.After(time.Second):
		t.Fatal("sender never reached receiver")
	}
	replacement := filepath.Join(dir, "replacement")
	if err := os.WriteFile(replacement, []byte(`{"_event":"diagnostic_delivery_gap"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	close(acknowledge)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("diagnostic_delivery_gap")) {
		t.Fatal("old ACK removed unacknowledged replacement", err)
	}
}

func TestAppendReconcilesOnlyOwnedOrphanTemporariesUnderInstallationLease(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".append-crashed-writer"), []byte("interrupted write"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unrelated"), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	o := &Outbox{dir: dir, namespace: "manager", limit: InstallationOutboxBytes, ctx: ctx}
	if err := o.store(appendRequest{id: "new-critical", data: []byte(`{"_event_id":"new-critical","_event":"execution_ended"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".append-crashed-writer")); !os.IsNotExist(err) {
		t.Fatal("owned orphan survived reconciliation", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "unrelated")); err != nil || string(data) != "preserve" {
		t.Fatal("unrelated state was changed", err)
	}
}
