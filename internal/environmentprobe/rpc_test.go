package environmentprobe

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestClosingSupersededListenerLeavesCurrentManagerSocket(t *testing.T) {
	directory, err := os.MkdirTemp("", "pdp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "probe.sock")
	closeFirst, err := Listen(t.Context(), socket, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer closeFirst()
	closeSecond, err := Listen(t.Context(), socket, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer closeSecond()
	closeFirst()
	if err := Check(t.Context(), socket); err != nil {
		t.Fatalf("the current Manager became unreachable: %v", err)
	}
}

func TestConfirmationEndpointSmokeDoesNotReplaceTheLiveSocket(t *testing.T) {
	directory, err := os.MkdirTemp("", "pdp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "probe.sock")
	closeProbe, err := Listen(t.Context(), socket, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := Smoke(t.Context(), socket); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 || entries[0].Name() != "probe.sock" {
		t.Fatalf("smoke left unexpected directory entries: %v, %v", entries, err)
	}
	if err := Check(t.Context(), socket); err != nil {
		t.Fatalf("live confirmation RPC is unavailable: %v", err)
	}
	response, err := unixClient(socket).Post("http://manager/confirm-environment", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("old confirmation route dispatched: %d", response.StatusCode)
	}
	closeProbe()
	if err := Check(t.Context(), socket); err == nil {
		t.Fatal("readiness accepted a stale socket")
	}
}
