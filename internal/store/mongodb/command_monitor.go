package mongodb

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
)

// slowMongoOperation marks a command or ping worth an immediate record. The
// driver's command duration excludes server selection and pool checkout;
// callers that need the full wait (the Manager lease) measure it themselves.
const slowMongoOperation = time.Second

// pendingCommandLimit bounds the request-id map that carries the collection
// name from a started event to its finished event.
const pendingCommandLimit = 1024

// commandMonitor logs slow and failed driver commands. It reads only the
// command name, database and collection name, never command or reply
// contents. Heartbeats use the server monitor, not this command monitor.
type commandMonitor struct {
	mu      sync.Mutex
	pending map[int64]string
	slow    time.Duration
	logger  func() *slog.Logger
}

func newCommandMonitor() *event.CommandMonitor {
	monitor := &commandMonitor{pending: map[int64]string{}, slow: slowMongoOperation, logger: slog.Default}
	return monitor.driverMonitor()
}

func (m *commandMonitor) driverMonitor() *event.CommandMonitor {
	return &event.CommandMonitor{
		Started: m.started,
		Succeeded: func(ctx context.Context, finished *event.CommandSucceededEvent) {
			m.finished(ctx, finished.CommandFinishedEvent, nil)
		},
		Failed: func(ctx context.Context, finished *event.CommandFailedEvent) {
			m.finished(ctx, finished.CommandFinishedEvent, finished.Failure)
		},
	}
}

func (m *commandMonitor) started(_ context.Context, started *event.CommandStartedEvent) {
	collection := commandCollection(started.CommandName, started.Command)
	if collection == "" {
		return
	}
	m.mu.Lock()
	if len(m.pending) < pendingCommandLimit {
		m.pending[started.RequestID] = collection
	}
	m.mu.Unlock()
}

func (m *commandMonitor) finished(_ context.Context, finished event.CommandFinishedEvent, failure error) {
	m.mu.Lock()
	collection := m.pending[finished.RequestID]
	delete(m.pending, finished.RequestID)
	m.mu.Unlock()
	slow := finished.Duration >= m.slow
	// A fast caller cancellation (a closed browser request) is not a database
	// problem; a slow one is still reported as slow.
	if !slow && (failure == nil || errors.Is(failure, context.Canceled)) {
		return
	}
	attrs := []slog.Attr{slog.String("event", "mongo_command"), slog.String("command_name", diagnostics.ID(finished.CommandName)), slog.String("database", diagnostics.ID(finished.DatabaseName)), slog.Int64("duration_ms", finished.Duration.Milliseconds()), slog.Bool("slow", slow)}
	if collection != "" {
		attrs = append(attrs, slog.String("collection", collection))
	}
	level, message, outcome := slog.LevelWarn, "Slow MongoDB command", "slow"
	if failure != nil {
		message, outcome = "MongoDB command failed", "failed"
		attrs = append(attrs, mongoErrorAttrs(failure)...)
		if !slow && expectedCommandFailure(failure) {
			level = slog.LevelDebug
		}
	}
	m.logger().LogAttrs(context.Background(), level, message, append(attrs, slog.String("outcome", outcome))...)
}

// expectedCommandFailure names server answers the store handles as normal
// flow: idempotent collection creation at every startup (NamespaceExists),
// missing namespaces and duplicate-key races. Fast ones stay at Debug.
func expectedCommandFailure(err error) bool {
	var server driver.Error
	if !errors.As(err, &server) {
		return false
	}
	switch server.Code {
	case 26, 48, 11000:
		return true
	}
	return false
}

// mongoErrorAttrs exports the server code and code name, or the safe local
// classification for network and context failures. The message is never read.
func mongoErrorAttrs(err error) []slog.Attr {
	var server driver.Error
	if errors.As(err, &server) {
		attrs := []slog.Attr{}
		if name := diagnostics.ID(server.Name); name != "" {
			attrs = append(attrs, slog.String("mongo_error_name", name))
		}
		switch {
		case server.Code != 0:
			return append(attrs, slog.String("error_code", strconv.Itoa(int(server.Code))))
		case server.NetworkError():
			return append(attrs, slog.String("error_code", "network_error"))
		}
	}
	for _, attr := range diagnostics.ErrorAttrs(err) {
		if attr.Key == "error_code" {
			return []slog.Attr{attr}
		}
	}
	return []slog.Attr{slog.String("error_code", "operation_failed")}
}

// commandCollection returns the target of a collection command: the string
// value of its first element (getMore names it in "collection"). Only the
// application's own collection names are exported verbatim.
func commandCollection(name string, command bson.Raw) string {
	if len(command) == 0 {
		return ""
	}
	var value bson.RawValue
	if name == "getMore" {
		value = command.Lookup("collection")
	} else if first, err := command.IndexErr(0); err == nil {
		value = first.Value()
	}
	collection, ok := value.StringValueOK()
	if !ok {
		return ""
	}
	for _, owned := range collectionNames {
		if collection == owned {
			return collection
		}
	}
	return "other"
}

// timedPing measures the existing readiness ping end to end, including server
// selection, and records it only when slow or failed.
func timedPing(ctx context.Context, logger *slog.Logger, ping func(context.Context) error) error {
	started := time.Now()
	err := ping(ctx)
	duration := time.Since(started)
	if err == nil && duration < slowMongoOperation {
		return err
	}
	attrs := append([]slog.Attr{slog.String("event", "mongo_ping"), slog.Int64("duration_ms", duration.Milliseconds())}, diagnostics.ContextAttrs(ctx, started)...)
	message, outcome := "Slow MongoDB ping", "slow"
	if err != nil {
		message, outcome = "MongoDB ping failed", "failed"
		attrs = append(attrs, mongoErrorAttrs(err)...)
	}
	logger.LogAttrs(context.Background(), slog.LevelWarn, message, append(attrs, slog.String("outcome", outcome))...)
	return err
}
