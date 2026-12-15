package sessionrecap

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestTypedHistoryThroughLongPromptWorker(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("fixtures/codex-0164.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sessions", "rollout-"+fixtureThread+".jsonl"), fixture, 0600); err != nil {
		t.Fatal(err)
	}
	// This is the production Legacy stdin launcher shape, not shell text parsing.
	launcher := "exec 3<\"$0\" || exit 1\n/bin/rm -- \"$0\" || exit 1\nexec \"$@\" <&3 3<&-"
	repo := &recapRepo{sandbox: session.Record{ID: "headless", OwnerID: "owner", LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true}, executions: []execution.Record{{ID: "long-prompt", Agent: &execution.AgentAnnotation{Kind: "codex"}, Argv: []string{"node", "-e", "/* compact hook wrapper */", "--", "/bin/sh", "-c", launcher, "/workspace/attachments/prompt.txt", "codex", "exec", "--json", "--", "-"}}}}
	generated := 0
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var stdout bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{
		Component: "manager", Address: receiver.LocalAddr().String(),
	}, &stdout)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	w := &Worker{Repository: repo, Logger: logger, Now: func() time.Time { return time.Date(2026, 10, 26, 12, 0, 10, 0, time.UTC) }}
	w.Executions = streamFunc(func(_ context.Context, owner, id string, _ uint64, emit func(execution.StreamFrame) error) error {
		if owner != "owner" || id != "long-prompt" {
			t.Errorf("unexpected stream scope: %s/%s", owner, id)
			return fmt.Errorf("unexpected stream scope")
		}
		return emit(execution.StreamFrame{Output: &execution.Event{Stream: "stdout", Data: `{"type":"thread.started","thread_id":"` + fixtureThread + `"}` + "\n"}})
	})
	w.readHistory = func(ctx context.Context, _ session.Record, threads []string) ([]recap.Source, error) {
		payload, _ := json.Marshal(map[string]any{"threads": threads})
		cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-e", historyScript, "pandbox-recap", base64.StdEncoding.EncodeToString(payload))
		cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
		out, err := cmd.Output()
		if err != nil {
			return nil, err
		}
		var report helperHistoryReport
		err = json.Unmarshal(out, &report)
		return report.Sources, err
	}
	w.generateSummary = func(_ context.Context, _ session.Record, source recap.Source, _ *recap.Record) (string, error) {
		generated++
		if source.History != "User: Fix login\n\nAssistant: Login fixed; tests pass." || strings.Contains(source.History, "PRIVATE") {
			t.Errorf("unexpected typed history: %q", source.History)
			return "", fmt.Errorf("unexpected typed history")
		}
		return "Login fixed; tests pass.", nil
	}
	for range 2 {
		w.Scan(t.Context(), repo.sandbox.OwnerID)
	}
	if generated != 1 || repo.saves != 1 || repo.sandbox.Recap == nil || repo.sandbox.Recap.SourceExecutionID != "long-prompt" {
		t.Fatal(generated, repo.saves, repo.sandbox.Recap)
	}
	// The exporter's sender can still write a warning to stdout; Close waits
	// for it to stop. Datagrams it already sent stay readable on the receiver.
	exporter.Close()
	events := recapLogRecords(t, &stdout)
	assertRecapStages(t, events, "bind:bound", "read:history_read", "generate:generated", "publish:saved")
	if err := receiver.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, local := range events {
		remote := readRecapGELF(t, receiver)
		if id, _ := local["event_id"].(string); id == "" {
			t.Fatalf("worker event has no event_id: %v", local)
		}
		for _, field := range []string{"event", "event_id", "recap_attempt_id", "session_id", "stage", "outcome", "duration_ms"} {
			if remote["_"+field] != local[field] {
				t.Fatalf("GELF and stdout disagree for %s: %v != %v", field, remote, local)
			}
		}
	}
}

func TestGenerationUsageSurvivesProductionLogging(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var stdout bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{
		Component: "manager", Address: receiver.LocalAddr().String(),
	}, &stdout)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	in, out, cache := int64(12), int64(5), int64(0)
	usage := &generationUsage{InputTokens: &in, OutputTokens: &out, CachedInput: &cache}
	generated := logger.With("model", "haiku").With(usage.fields()...)
	logRecapStage(t.Context(), generated, "generate", "generated", time.Second)
	// The exporter's sender can still write a warning to stdout; Close waits
	// for it to stop. Datagrams it already sent stay readable on the receiver.
	exporter.Close()
	events := recapLogRecords(t, &stdout)
	if len(events) != 1 {
		t.Fatalf("expected one generation event, got %d", len(events))
	}
	if err := receiver.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	remote := readRecapGELF(t, receiver)
	for _, field := range []slog.Attr{slog.String("model", "haiku"), slog.Int("model_input_count", 12),
		slog.Int("model_output_count", 5), slog.Int("model_cache_read_count", 0)} {
		want := field.Value.Any()
		if i, ok := want.(int64); ok {
			want = float64(i)
		}
		if events[0][field.Key] != want || remote["_"+field.Key] != want {
			t.Fatalf("%s was not exported to stdout and GELF", field.Key)
		}
	}
}

func readRecapGELF(t *testing.T, receiver *net.UDPConn) map[string]any {
	t.Helper()
	packet := make([]byte, 65536)
	n, _, err := receiver.ReadFromUDP(packet)
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(bytes.NewReader(packet[:n]))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var m map[string]any
	if err := json.NewDecoder(z).Decode(&m); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(m)
	if err != nil || strings.Contains(string(raw), "Fix login") || strings.Contains(string(raw), "Login fixed") {
		t.Fatalf("history or recap leaked into GELF: %s (%v)", raw, err)
	}
	return m
}
