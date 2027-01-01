package httpapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

type statisticsStreamSource struct {
	saved, slow chan struct{}
	calls       atomic.Int32
}

func (s *statisticsStreamSource) Saved() <-chan struct{} { return s.saved }
func (*statisticsStreamSource) DiskVersion(context.Context) ([2]time.Time, error) {
	return [2]time.Time{}, nil
}
func (*statisticsStreamSource) Readings(context.Context, string) (resources.Readings, error) {
	return resources.Readings{}, nil
}
func (s *statisticsStreamSource) Statistics(ctx context.Context, owner, sandbox string, period resources.Range) (resources.Statistics, error) {
	s.calls.Add(1)
	if sandbox == "slow" {
		close(s.slow)
		<-ctx.Done()
	}
	if owner != auth.OwnerID {
		panic("wrong owner")
	}
	to := time.Now().UTC()
	return resources.Statistics{From: to.Add(-period.Duration), To: to}, nil
}

type statisticsAuth struct {
	browserDiagnosticRepository
	revoked atomic.Bool
}

func (s *statisticsAuth) WebSessionByTokenHash(ctx context.Context, hash string, now time.Time) (auth.WebSession, error) {
	if s.revoked.Load() {
		return auth.WebSession{}, auth.ErrInvalidSession
	}
	return s.browserDiagnosticRepository.WebSessionByTokenHash(ctx, hash, now)
}

func (*statisticsAuth) ServiceTokenByHash(context.Context, string) (auth.ServiceToken, error) {
	return auth.ServiceToken{ID: "read", Scopes: []string{"sessions:read"}}, nil
}
func (*statisticsAuth) TouchServiceToken(context.Context, string, time.Time) error { return nil }

// A live stream can discover a change before the next poll. The browser
// must receive it then, since the poll will see an unchanged version.
func TestLiveReadingsWakeWorkspaceStatistics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		manager, err := workspace.NewManager(ctx, workspaceStreamSource{}, workspace.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		sub, err := manager.Subscribe(ctx, auth.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()

		disk := &liveSource{}
		feed := newStatisticsFeed(ctx, &statisticsStreamSource{}, disk)
		latest := newLatestReadings(ctx, feed, nil)
		frames, leave := latest.watch()
		<-frames
		leave()

		browser := newWorkspaceStatistics(ctx, feed, sub, auth.OwnerID)
		browser.control(statisticsControl{Type: "statistics.subscribe", RequestID: 1, Range: "1h"})
		wantVersion := func(want uint64) {
			t.Helper()
			for {
				frame, err := sub.NextFrame(ctx)
				if err != nil {
					t.Fatalf("waiting for storage version %d before the next poll: %v", want, err)
				}
				if frame.Type == "statistics.snapshot" {
					if frame.StatisticsStorageVersion != want {
						t.Fatalf("storage version = %d, want %d", frame.StatisticsStorageVersion, want)
					}
					browser.writtenStorage.Store(want)
					return
				}
			}
		}
		wantVersion(1)
		disk.mu.Lock()
		disk.version.Requested++
		disk.mu.Unlock()
		_, leave = latest.watch()
		defer leave()
		wantVersion(2)
	})
}

func TestWorkspaceStatisticsCookieNegotiationRangesAndRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	cfg := workspace.DefaultConfig()
	cfg.HeartbeatEvery = 30 * time.Millisecond
	manager, err := workspace.NewManager(ctx, workspaceStreamSource{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	repository := &statisticsAuth{}
	service, err := auth.NewService(repository)
	if err != nil {
		t.Fatal(err)
	}
	source := &statisticsStreamSource{saved: make(chan struct{}, 1), slow: make(chan struct{})}
	feed := newStatisticsFeed(ctx, source, nil)
	api := workspaceAPI{manager: manager, sessions: sessionAPI{auth: authAPI{service: service}}, statistics: feed}
	server := httptest.NewServer(http.HandlerFunc(api.stream))
	defer server.Close()
	write := func(conn *websocket.Conn, value any) {
		t.Helper()
		if err := wsjson.Write(ctx, conn, value); err != nil {
			t.Fatal(err)
		}
	}
	read := func(conn *websocket.Conn) map[string]json.RawMessage {
		t.Helper()
		var frame map[string]json.RawMessage
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	next := func(conn *websocket.Conn, kind string) map[string]json.RawMessage {
		t.Helper()
		for {
			frame := read(conn)
			if string(frame["type"]) == string(statisticsTestJSON(t, kind)) {
				return frame
			}
			if strings.Contains(string(frame["type"]), "statistics.") {
				t.Fatalf("unexpected Statistics delivery: %s", frame["type"])
			}
		}
	}
	connect := func(header http.Header) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, server.URL, &websocket.DialOptions{Subprotocols: []string{workspace.Subprotocol}, HTTPHeader: header})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		conn.SetReadLimit(statisticsFrameLimit)
		write(conn, workspace.Subscribe{Type: "subscribe"})
		next(conn, "snapshot.end")
		return conn
	}

	bearer := connect(http.Header{"Authorization": {"Bearer sessions-read"}})
	if heartbeat := next(bearer, "heartbeat"); heartbeat["capabilities"] != nil {
		t.Fatalf("bearer received capability: %s", heartbeat["capabilities"])
	}
	write(bearer, statisticsControl{Type: "statistics.subscribe", Range: "30d", RequestID: 1})
	next(bearer, "heartbeat")

	owner := connect(http.Header{"Cookie": {auth.SessionCookieName + "=browser-secret"}})
	heartbeat := next(owner, "heartbeat")
	var capabilities map[string]bool
	if err := json.Unmarshal(heartbeat["capabilities"], &capabilities); err != nil || !capabilities["statistics"] {
		t.Fatalf("owner capability = %s, %v", heartbeat["capabilities"], err)
	}
	source.saved <- struct{}{}
	next(owner, "heartbeat")
	if source.calls.Load() != 0 {
		t.Fatal("statistics queried before an opt-in cookie subscription")
	}
	write(owner, statisticsControl{Type: "statistics.subscribe", Range: "1h", Sandbox: "slow", RequestID: 2})
	select {
	case <-source.slow:
	case <-ctx.Done():
		t.Fatal("initial range never started")
	}
	write(owner, statisticsControl{Type: "statistics.subscribe", Range: "30d", RequestID: 3})
	first := next(owner, "statistics.snapshot")
	if string(first["request_id"]) != "3" || first["sequence"] != nil || first["epoch"] != nil {
		t.Fatalf("unexpected range frame: %+v", first)
	}
	source.saved <- struct{}{}
	if frame := next(owner, "statistics.snapshot"); string(frame["request_id"]) != "3" {
		t.Fatalf("saved point sent to retired range: %s", frame["request_id"])
	}
	write(owner, statisticsControl{Type: "statistics.unsubscribe"})
	next(owner, "heartbeat")
	source.saved <- struct{}{}
	next(owner, "heartbeat")

	write(owner, statisticsControl{Type: "statistics.subscribe", Range: "6h", RequestID: 4})
	next(owner, "statistics.snapshot")
	repository.revoked.Store(true)
	source.saved <- struct{}{}
	_, data, err := owner.Read(ctx)
	if err == nil && strings.Contains(string(data), "statistics.") {
		t.Fatal("revoked session received statistics")
	}
	for err == nil {
		_, data, err = owner.Read(ctx)
		if err == nil && strings.Contains(string(data), "statistics.") {
			t.Fatal("revoked session received statistics")
		}
	}
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("revocation closed with %v", err)
	}
}

func statisticsTestJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStatisticsSnapshotThirtyDaysFitsWorkspaceBudget(t *testing.T) {
	at := time.Now().UTC()
	memory, cpu, sandboxCPU := uint64(math.MaxInt64), 99.99999999999999, 12.345678901234567
	coverage := &resources.MetricCoverage{Known: 100, Expected: 100, AgeSeconds: new(int64)}
	*coverage.AgeSeconds = 85
	data := &resources.Statistics{From: at.Add(-resources.LongRetention), To: at}
	fs := &resources.FilesystemUsage{UsedBytes: math.MaxInt64, TotalBytes: math.MaxInt64, AvailableBytes: math.MaxInt64}
	sandboxBytes := int64(math.MaxInt64)
	disk := &resources.AttributedUsage{Bytes: &sandboxBytes, UnknownObjects: 100}
	for i := range resources.MaxGraphPoints {
		at := at.Add(-time.Duration(i) * 21 * time.Minute)
		data.Compute.Points = append(data.Compute.Points, resources.ComputePoint{At: at, CPUPercent: &cpu, CPUs: 100, MemoryBytes: &memory, MemoryTotal: math.MaxInt64, SandboxVCPU: &sandboxCPU, SandboxMemory: &memory,
			CPUCoverage: coverage, MemoryCoverage: coverage, SandboxCPUCoverage: coverage, SandboxRAMCoverage: coverage})
		data.SandboxDisk.Points = append(data.SandboxDisk.Points, resources.DiskPoint{At: at, Sandbox: disk})
		data.Filesystem.Points = append(data.Filesystem.Points, resources.DiskPoint{At: at, Filesystem: fs})
	}
	for range 100 {
		data.Sandboxes = append(data.Sandboxes, resources.SandboxReading{ID: strings.Repeat("s", 36), Compute: &resources.SandboxCompute{VCPU: &sandboxCPU, MemoryBytes: &memory, CPUCoverage: coverage, MemoryCoverage: coverage}, Disk: disk})
	}
	payload := statisticsTestJSON(t, statisticsMessage{Type: "statistics.snapshot", RequestID: 1234, Data: data})
	if len(payload) >= statisticsFrameLimit || statisticsFrameLimit >= workspace.DefaultConfig().ClientQueueBytes {
		t.Fatalf("30-day snapshot size %d, frame budget %d", len(payload), statisticsFrameLimit)
	}
	t.Logf("30-day snapshot with %d points on each stream: %d bytes", resources.MaxGraphPoints, len(payload))
}
