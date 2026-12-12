package gelftransport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOutboxRetryConfirmsDirectoryAfterRenameFailure(t *testing.T) {
	dir := t.TempDir()
	failure := errors.New("directory sync unavailable")
	attempts := 0
	o := &Outbox{dir: dir, namespace: "test", limit: InstallationOutboxBytes, ctx: context.Background(), syncDirectory: func(dir string) error {
		attempts++
		if attempts <= 2 {
			return failure
		}
		return syncLogDirectory(dir, (*os.File).Sync)
	}}
	request := appendRequest{id: "same-event", data: []byte(`{"_event_id":"same-event"}`)}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := o.store(request); !errors.Is(err, failure) {
			t.Fatalf("attempt %d acknowledged without directory durability: %v", attempt, err)
		}
		files, err := filepath.Glob(filepath.Join(dir, "*.gelf"))
		if err != nil || len(files) != 1 {
			t.Fatalf("rename did not leave one deduplicated record: %v %v", files, err)
		}
	}
	if err := o.store(request); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 {
		t.Fatalf("directory sync attempts = %d", attempts)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.gelf"))
	if len(files) != 1 {
		t.Fatalf("retry duplicated event: %v", files)
	}
	if raw, err := os.ReadFile(files[0]); err != nil || string(raw) != string(request.data) {
		t.Fatalf("event changed: %s %v", raw, err)
	}
}

func TestOutboxMeasuresFileAndDirectorySync(t *testing.T) {
	outbox := &Outbox{dir: t.TempDir(), namespace: "test", limit: InstallationOutboxBytes, ctx: t.Context()}
	request := appendRequest{id: "same-event", data: []byte(`{"_event_id":"same-event"}`)}
	if err := outbox.store(request); err != nil {
		t.Fatal(err)
	}
	if got := outbox.SyncStats(); got.Calls != 2 || got.Total < got.Max || got.Max <= 0 {
		t.Fatalf("new outbox record Syncs = %+v", got)
	}
	if err := outbox.store(request); err != nil {
		t.Fatal(err)
	}
	if got := outbox.SyncStats(); got.Calls != 3 || got.Total < got.Max || got.Max <= 0 {
		t.Fatalf("outbox retry Syncs = %+v", got)
	}
}
