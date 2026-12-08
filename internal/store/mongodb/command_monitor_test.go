package mongodb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
)

func TestCommandMonitorLogsSlowAndFailedCommandsWithoutContents(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	monitor := &commandMonitor{pending: map[int64]string{}, slow: time.Second, logger: func() *slog.Logger { return logger }}
	callbacks := monitor.driverMonitor()
	command := func(name, collection string) bson.Raw {
		raw, _ := bson.Marshal(bson.D{{Key: name, Value: collection}, {Key: "filter", Value: bson.D{{Key: "holder_id", Value: "PRIVATE_CANARY"}}}})
		return raw
	}
	finished := func(id int64, name string, duration time.Duration) event.CommandFinishedEvent {
		return event.CommandFinishedEvent{RequestID: id, CommandName: name, DatabaseName: "pandbox", Duration: duration}
	}
	callbacks.Started(context.Background(), &event.CommandStartedEvent{RequestID: 1, CommandName: "findAndModify", DatabaseName: "pandbox", Command: command("findAndModify", ManagerLocksCollection)})
	callbacks.Succeeded(context.Background(), &event.CommandSucceededEvent{CommandFinishedEvent: finished(1, "findAndModify", 1500*time.Millisecond), Reply: command("value", "PRIVATE_CANARY")})
	callbacks.Started(context.Background(), &event.CommandStartedEvent{RequestID: 2, CommandName: "find", DatabaseName: "pandbox", Command: command("find", "foreign_PRIVATE_CANARY")})
	callbacks.Failed(context.Background(), &event.CommandFailedEvent{CommandFinishedEvent: finished(2, "find", 3*time.Millisecond), Failure: driver.Error{Code: 11600, Name: "InterruptedAtShutdown", Message: "PRIVATE_CANARY"}})
	// Fast successes and fast caller cancellations stay quiet.
	callbacks.Started(context.Background(), &event.CommandStartedEvent{RequestID: 3, CommandName: "find", DatabaseName: "pandbox", Command: command("find", SessionsCollection)})
	callbacks.Succeeded(context.Background(), &event.CommandSucceededEvent{CommandFinishedEvent: finished(3, "find", 10*time.Millisecond)})
	callbacks.Failed(context.Background(), &event.CommandFailedEvent{CommandFinishedEvent: finished(4, "find", 10*time.Millisecond), Failure: context.Canceled})
	callbacks.Failed(context.Background(), &event.CommandFailedEvent{CommandFinishedEvent: finished(5, "ping", 10*time.Millisecond), Failure: context.DeadlineExceeded})
	// Idempotent startup collection creation answers NamespaceExists; at the
	// default Info level that expected answer is not exported.
	callbacks.Failed(context.Background(), &event.CommandFailedEvent{CommandFinishedEvent: finished(6, "create", time.Millisecond), Failure: driver.Error{Code: 48, Name: "NamespaceExists"}})

	if strings.Contains(output.String(), "PRIVATE_CANARY") {
		t.Fatalf("command or reply contents reached the log: %s", output.String())
	}
	records := decodeRecords(t, output.Bytes())
	if len(records) != 3 {
		t.Fatalf("records = %d, want slow + failed + deadline: %s", len(records), output.String())
	}
	slow, failed, deadline := records[0], records[1], records[2]
	if slow["event"] != "mongo_command" || slow["outcome"] != "slow" || slow["command_name"] != "findAndModify" || slow["collection"] != ManagerLocksCollection || slow["duration_ms"] != float64(1500) || slow["level"] != "WARN" {
		t.Fatalf("slow record = %v", slow)
	}
	if failed["outcome"] != "failed" || failed["collection"] != "other" || failed["error_code"] != "11600" || failed["mongo_error_name"] != "InterruptedAtShutdown" || failed["duration_ms"] != float64(3) {
		t.Fatalf("failed record = %v", failed)
	}
	if deadline["command_name"] != "ping" || deadline["error_code"] != "deadline_exceeded" || deadline["collection"] != nil {
		t.Fatalf("deadline record = %v", deadline)
	}
	if len(monitor.pending) != 0 {
		t.Fatalf("pending request ids leaked: %d", len(monitor.pending))
	}
}

func TestCommandMonitorPendingMapIsBounded(t *testing.T) {
	monitor := &commandMonitor{pending: map[int64]string{}, slow: time.Second, logger: slog.Default}
	raw, _ := bson.Marshal(bson.D{{Key: "find", Value: SessionsCollection}})
	for id := range int64(pendingCommandLimit + 10) {
		monitor.started(context.Background(), &event.CommandStartedEvent{RequestID: id, CommandName: "find", Command: raw})
	}
	if len(monitor.pending) != pendingCommandLimit {
		t.Fatalf("pending = %d, want %d", len(monitor.pending), pendingCommandLimit)
	}
}

func TestTimedPingLogsOnlySlowOrFailedPing(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	if err := timedPing(context.Background(), logger, func(context.Context) error { return nil }); err != nil || output.Len() != 0 {
		t.Fatalf("fast ping = %v, logged %q", err, output.String())
	}
	failure := errors.New("PRIVATE_CANARY")
	if err := timedPing(context.Background(), logger, func(context.Context) error { return failure }); err != failure {
		t.Fatalf("ping error was not returned unchanged: %v", err)
	}
	records := decodeRecords(t, output.Bytes())
	if len(records) != 1 || records[0]["event"] != "mongo_ping" || records[0]["outcome"] != "failed" || records[0]["error_code"] != "operation_failed" || strings.Contains(output.String(), "PRIVATE_CANARY") {
		t.Fatalf("failed ping record = %s", output.String())
	}
}

func decodeRecords(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}
