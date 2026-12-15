//go:build e2e

package httpapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	terminalDomain "github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
	"github.com/koltsovdev/pandbox/internal/tools"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"gopkg.in/Graylog2/go-gelf.v2/gelf"
)

type gelfFixture struct {
	conn   *net.UDPConn
	events []map[string]any
	chunks map[string]*gelfChunkSet
}

type gelfChunkSet struct {
	parts        [][]byte
	count, bytes int
	started      time.Time
}

func (f *gelfFixture) wait(t *testing.T, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		_ = f.conn.SetReadDeadline(deadline)
		raw := make([]byte, 65536)
		n, peer, err := f.conn.ReadFromUDP(raw)
		if err != nil {
			t.Fatalf("GELF receipt missing: %v (%d received)", err, len(f.events))
		}
		raw = raw[:n]
		if len(raw) >= 2 && raw[0] == 0x1e && raw[1] == 0x0f {
			if len(raw) < 12 || raw[11] == 0 || raw[11] > 128 || raw[10] >= raw[11] {
				t.Fatal("invalid GELF chunk header")
			}
			if f.chunks == nil {
				f.chunks = map[string]*gelfChunkSet{}
			}
			for id, set := range f.chunks {
				if time.Since(set.started) > 5*time.Second {
					t.Fatalf("incomplete GELF message %s: %d/%d", id, set.count, len(set.parts))
				}
			}
			id := peer.String() + ":" + hex.EncodeToString(raw[2:10])
			set := f.chunks[id]
			if set == nil {
				if len(f.chunks) >= 64 {
					t.Fatal("GELF fixture pending chunk budget exhausted")
				}
				set = &gelfChunkSet{parts: make([][]byte, int(raw[11])), started: time.Now()}
				f.chunks[id] = set
			}
			if len(set.parts) != int(raw[11]) {
				t.Fatal("GELF chunk count changed")
			}
			index := int(raw[10])
			if set.parts[index] == nil {
				set.parts[index] = append([]byte{}, raw[12:]...)
				set.count++
				set.bytes += len(raw) - 12
			} else if !bytes.Equal(set.parts[index], raw[12:]) {
				t.Fatal("GELF duplicate chunk changed")
			}
			if set.bytes > 1<<20 {
				t.Fatal("GELF fixture message budget exceeded")
			}
			if set.count < len(set.parts) {
				continue
			}
			raw = bytes.Join(set.parts, nil)
			delete(f.chunks, id)
		}
		if len(raw) > 2 && raw[0] == 0x1f && raw[1] == 0x8b {
			z, e := gzip.NewReader(bytes.NewReader(raw))
			if e != nil {
				t.Fatal(e)
			}
			raw, e = io.ReadAll(io.LimitReader(z, 1<<20+1))
			_ = z.Close()
			if e != nil {
				t.Fatal(e)
			}
			if len(raw) > 1<<20 {
				t.Fatal("GELF fixture decompressed budget exceeded")
			}
		}
		var event map[string]any
		if err = json.Unmarshal(raw, &event); err != nil {
			t.Fatalf("invalid actual GELF datagram: %v", err)
		}
		f.events = append(f.events, event)
		if match(event) {
			return event
		}
	}
	t.Fatal("matching GELF receipt missing")
	return nil
}
func assertGraylogPermission(event map[string]any, sandbox, terminal string) error {
	for key, want := range map[string]any{"_service": "pandbox-v1", "_component": "codex_observer", "_event": "codex_observer_failed", "_error_code": "EACCES", "_syscall": "mkdir", "_sandbox_id": sandbox, "_terminal_id": terminal, "_euid": float64(1000), "_requested_uid": float64(1000), "_adapter_contract": tools.CodexObserverContractV1, "_metadata_provider": tools.CodexObserverProviderV1} {
		if event[key] != want {
			return fmt.Errorf("%s=%v want %v", key, event[key], want)
		}
	}
	path, _ := event["_path"].(string)
	if !strings.HasPrefix(path, "/tmp/.pandbox-codex-") {
		return fmt.Errorf("managed path missing: %q", path)
	}
	for _, key := range []string{"_image_id", "_artifact_key", "_installation_id"} {
		if value, ok := event[key].(string); !ok || value == "" {
			return fmt.Errorf("frozen/correlation identity missing: %s", key)
		}
	}
	return nil
}
func TestGraylogDiagnosticDelivery(t *testing.T) {
	t.Run("chunked_udp_receiver", testGELFChunkReceiver)
	uri, image, workspaceImage := os.Getenv("MONGO_TEST_URI"), os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE"), os.Getenv("PANDBOX_TEST_WORKSPACE_IMAGE")
	if uri == "" || image == "" || workspaceImage == "" {
		t.Skip("real Docker/Mongo workspace images required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	fixture := &gelfFixture{conn: receiver}
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: fmt.Sprintf("127.0.0.1:%d", receiver.LocalAddr().(*net.UDPAddr).Port), Environment: "ci", Component: "manager", DeploymentID: "graylog-fixture"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = fmt.Sprintf("/pandbox_graylog_%d", time.Now().UnixNano())
	store, err := mongodb.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = store.Close(closeCtx)
	})
	seedReadyDefaultE2E(t, ctx, store, image, workspaceImage)
	installation, err := store.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prepareCIAuthVolume(t, installation)
	runtime, err := dockerRuntime.Open(installation, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	retainedfiles.Register(t, store, installation)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		managed, e := runtime.ListManaged(cleanup)
		if e != nil {
			t.Error(e)
			return
		}
		for _, sandbox := range managed {
			if e = runtime.Delete(cleanup, sandbox); e != nil {
				t.Error(e)
			}
		}
	}()
	sessions, err := session.NewService(store, runtime, e2eProvisioner{runtime: runtime}, e2eImages{image: image})
	if err != nil {
		t.Fatal(err)
	}
	controller, err := session.NewController(ctx, 1, store, runtime, runtime, e2eProvisioner{runtime: runtime}, e2eImages{image: image}, session.DefaultControllerConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}
	if err = sessions.SetController(controller); err != nil {
		t.Fatal(err)
	}
	controller.Start()
	defer controller.Close()
	terminals, err := terminalDomain.NewService(ctx, store, sessions, runtime, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer terminals.Shutdown()
	first := createReadyRuntimeLossSession(t, ctx, sessions, "graylog-denied-observer")
	// This chmod is confined to this owned TEST container. Production privileges,
	// native ACLs, legacy resources and user data are not repaired by diagnostics.
	command := exec.CommandContext(ctx, "docker", "exec", "--user", "0:0", first.ContainerID, "chmod", "0555", "/tmp")
	if output, e := command.CombinedOutput(); e != nil {
		t.Fatalf("permission fixture: %v %s", e, output)
	}
	_, _ = terminals.Open(ctx, terminalDomain.OpenRequest{OwnerID: "owner", SessionID: first.ID, OperationID: "graylog-denied-terminal", LaunchKind: "codex", Argv: []string{"/bin/bash", "-ic", "/opt/pandbox/runtime/bin/pandbox-codex-launch; exec /bin/bash -i"}})
	saved, err := store.TerminalByOperation(ctx, first.ID, "graylog-denied-terminal")
	if err != nil {
		t.Fatal(err)
	}
	// Open accepts a durable operation before asynchronous startup. The failure
	// must be observed through its actual state and audit, not a synchronous ACK.
	saved = waitGraylogTerminalState(t, ctx, terminals, saved.ID, terminalDomain.StateEnded)
	if saved.EndReason != terminalDomain.EndStartFailed {
		t.Fatalf("permission fixture ended for another reason: %+v", saved)
	}
	if saved.OpenOutcome == terminalDomain.OpenOutcomeRejectedBeforeAcceptance {
		t.Fatalf("permission fixture did not reach the observer: code=%s reason=%s", saved.OpenErrorCode, saved.OpenErrorReason)
	}
	recorder := observability.NewRecorder(logger, installation)
	collector, err := observability.NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatal(err)
	}
	collector.SetSessions(store)
	testReliableIncidentHTTP(t, ctx, runtime, sessions, store, first, installation)
	if err = collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	received := fixture.wait(t, func(e map[string]any) bool {
		return e["_event"] == "codex_observer_failed" && e["_sandbox_id"] == first.ID
	})
	if err = assertGraylogPermission(received, first.ID, saved.ID); err != nil {
		t.Fatalf("permission envelope: %v", err)
	}
	encoded, _ := json.Marshal(received)
	t.Logf("PANDBOX_GELF_RECEIPT:%s", encoded)
	// Negative controls inspect the actual decoded receipt. Removing either the
	// diagnostic or production exporter identity must make acceptance fail.
	for _, key := range []string{"_error_code", "_service", "_metadata_provider"} {
		value := received[key]
		delete(received, key)
		if assertGraylogPermission(received, first.ID, saved.ID) == nil {
			t.Fatalf("negative control accepted missing %s", key)
		}
		received[key] = value
	}
	if err = collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	assertGELFReplayIdentity(t, recorder, fixture, received)
	// Ordinary Terminal remains usable after removing the TEST fault.
	if output, e := exec.CommandContext(ctx, "docker", "exec", "--user", "0:0", first.ContainerID, "chmod", "1777", "/tmp").CombinedOutput(); e != nil {
		t.Fatalf("test fixture restore: %v %s", e, output)
	}
	plain, err := terminals.Open(ctx, terminalDomain.OpenRequest{OwnerID: "owner", SessionID: first.ID, OperationID: "graylog-normal-terminal", Argv: []string{"/bin/sh", "-c", "printf 'PTY_OUTPUT_SENTINEL\n'; exec sleep 30"}})
	if err != nil {
		t.Fatalf("normal Terminal after diagnostic: %+v %v", plain, err)
	}
	waitGraylogTerminalState(t, ctx, terminals, plain.ID, terminalDomain.StateRunning)
	if err = collector.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	next := fixture.wait(t, func(event map[string]any) bool {
		return event["_action"] == "terminal_started" && event["_resource_id"] == plain.ID
	})
	if next["_event_id"] == received["_event_id"] || next["_runtime_incarnation"] != received["_runtime_incarnation"] || next["_sequence"].(float64) <= received["_sequence"].(float64) {
		t.Fatalf("new runtime event identity invalid: old=%v/%v new=%v/%v", received["_event_id"], received["_sequence"], next["_event_id"], next["_sequence"])
	}
	t.Logf("PANDBOX_GELF_NEW_EVENT_RECEIPT old=%v/%v new=%v/%v", received["_event_id"], received["_sequence"], next["_event_id"], next["_sequence"])

	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	selfName, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	self, err := docker.ContainerInspect(ctx, selfName, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	network, ip := "", ""
	for name, endpoint := range self.Container.NetworkSettings.Networks {
		if endpoint.IPAddress.IsValid() {
			network, ip = name, endpoint.IPAddress.String()
			break
		}
	}
	if ip == "" {
		t.Fatal("receiver namespace has no shared Docker bridge address")
	}
	address := net.JoinHostPort(ip, fmt.Sprint(receiver.LocalAddr().(*net.UDPAddr).Port))
	for _, producer := range []struct{ component, image string }{{"manager", os.Getenv("PANDBOX_TEST_MANAGER_IMAGE")}, {"tool_worker", os.Getenv("PANDBOX_TEST_WORKER_IMAGE")}} {
		if producer.image == "" {
			t.Fatal("actual production image missing")
		}
		created, e := docker.ContainerCreate(ctx, client.ContainerCreateOptions{Name: fmt.Sprintf("pandbox-graylog-%s-%d", producer.component, time.Now().UnixNano()), Config: &containertypes.Config{Image: producer.image, Env: []string{"GRAYLOG_ADDR=" + address, "GRAYLOG_ENV=ci", "PANDBOX_DEPLOYMENT_OWNER=graylog-fixture", "MONGO_URI=retired-alias-fixture"}, Labels: ciResourceLabels(t)}, HostConfig: &containertypes.HostConfig{NetworkMode: containertypes.NetworkMode(network), Resources: containertypes.Resources{Memory: 128 << 20}}})
		if e != nil {
			t.Fatal(e)
		}
		id := created.ID
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			_, removeErr := docker.ContainerRemove(cleanup, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
			if removeErr != nil {
				t.Error(removeErr)
			}
		})
		if _, e = docker.ContainerStart(ctx, id, client.ContainerStartOptions{}); e != nil {
			t.Fatal(e)
		}
		marker := fixture.wait(t, func(event map[string]any) bool {
			return event["_component"] == producer.component && event["_event"] == "diagnostics_ready"
		})
		expected := os.Getenv("PANDBOX_TEST_BUILD_SHA")
		if marker["_build_commit"] != expected || marker["_deployment_id"] != "graylog-fixture" {
			t.Fatalf("startup release/namespace: %#v", marker)
		}
		stopped := fixture.wait(t, func(event map[string]any) bool {
			return event["_component"] == producer.component && event["_event"] == "process_stopped"
		})
		if stopped["_error"] != "mongo_uri_alias_removed" || stopped["_error_code"] != "mongo_uri_alias_removed" || stopped["_error_parameter"] != "PANDBOX_MONGO_URI" {
			t.Fatalf("production validation reason lost: %#v", stopped)
		}
		proof, _ := json.Marshal(map[string]any{"startup": marker, "failure": stopped})
		t.Logf("PANDBOX_GELF_PRODUCER_RECEIPT:%s", proof)
	}
	for _, event := range fixture.events {
		raw, _ := json.Marshal(event)
		for _, secret := range []string{"TOKEN_SENTINEL", "PROMPT_SENTINEL", "AUTH_CONTENT_SENTINEL", "PTY_OUTPUT_SENTINEL"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("secret in GELF receipt")
			}
		}
	}
	t.Log("PANDBOX_CI_PASS:graylog-diagnostic-delivery")
}

func TestGELFChunkReceiver(t *testing.T) { testGELFChunkReceiver(t) }

func testGELFChunkReceiver(t *testing.T) {
	t.Helper()
	receiver, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	writer, err := gelf.NewUDPWriter(receiver.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	var safe strings.Builder
	for index := 0; index < 512; index++ {
		sum := sha256.Sum256([]byte(fmt.Sprint("safe-chunk-fixture-", index)))
		safe.WriteString(hex.EncodeToString(sum[:]))
	}
	message := &gelf.Message{Version: "1.1", Host: "fixture", Short: "safe chunked fixture", Extra: map[string]interface{}{"_event": "chunk_fixture", "_safe_metadata": safe.String()}}
	sent := make(chan error, 1)
	go func() { sent <- writer.WriteMessage(message) }()
	fixture := &gelfFixture{conn: receiver}
	event := fixture.wait(t, func(event map[string]any) bool { return event["_event"] == "chunk_fixture" })
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if event["_safe_metadata"] != safe.String() {
		t.Fatal("real chunked GELF delivery lost metadata")
	}
}

func waitGraylogTerminalState(t *testing.T, ctx context.Context, service *terminalDomain.Service, id string, want terminalDomain.State) terminalDomain.Record {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		record, err := service.Get(ctx, "owner", id)
		if err != nil {
			t.Fatal(err)
		}
		if record.State == want {
			return record
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s did not reach %s: %+v", id, want, record)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A total event count is not a replay identity: asynchronous runtime activity
// can legitimately arrive between collections. Replay the exact old sequence,
// then consume a distinct probe through the real exporter as a FIFO barrier.
func assertGELFReplayIdentity(t *testing.T, recorder *observability.Recorder, fixture *gelfFixture, received map[string]any) {
	t.Helper()
	oldID, _ := received["_event_id"].(string)
	incarnation, _ := received["_runtime_incarnation"].(string)
	sequence, _ := received["_sequence"].(float64)
	action, _ := received["_action"].(string)
	if oldID == "" || incarnation == "" || sequence < 1 {
		t.Fatalf("missing replay identity: id=%s incarnation=%s sequence=%v", oldID, incarnation, sequence)
	}
	before := recorder.Snapshot().AuditEventsTotal
	accepted, err := recorder.RecordAgentDurable(observability.Event{Action: action, RuntimeIncarnation: incarnation, Sequence: uint64(sequence)})
	if err != nil || accepted || recorder.Snapshot().AuditEventsTotal != before {
		t.Fatalf("old event accepted again: id=%s incarnation=%s sequence=%v accepted=%t error=%v", oldID, incarnation, sequence, accepted, err)
	}
	// This isolated probe namespace cannot consume a real runtime's next cursor.
	probe := observability.Event{Action: "diagnostic_replay_probe", RuntimeIncarnation: incarnation + "-replay-probe", Sequence: 1, ResourceType: "runtime", ResourceID: incarnation}
	accepted, err = recorder.RecordAgentDurable(probe)
	if err != nil || !accepted {
		t.Fatalf("new probe rejected after old replay: old=%s/%v error=%v", oldID, sequence, err)
	}
	next := fixture.wait(t, func(event map[string]any) bool {
		return event["_event"] == probe.Action && event["_runtime_incarnation"] == probe.RuntimeIncarnation
	})
	counts := map[string]int{}
	for _, event := range fixture.events {
		id, _ := event["_event_id"].(string)
		counts[id]++
	}
	newID, _ := next["_event_id"].(string)
	if newID == "" || oldID == newID || counts[oldID] != 1 || counts[newID] != 1 {
		t.Fatalf("GELF identity replay: old=%s/%v count=%d new=%s/%v count=%d", oldID, sequence, counts[oldID], newID, next["_sequence"], counts[newID])
	}
	t.Logf("PANDBOX_GELF_REPLAY_IDENTITY_PASS old=%s/%v deliveries=%d new=%s/%v deliveries=%d", oldID, sequence, counts[oldID], newID, next["_sequence"], counts[newID])
}

func TestGELFReplayIdentityAllowsNewEvents(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: fmt.Sprintf("127.0.0.1:%d", receiver.LocalAddr().(*net.UDPAddr).Port), Component: "manager", Environment: "ci"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	recorder := observability.NewRecorder(logger, "replay-fixture")
	old := observability.Event{Action: "terminal_started", RuntimeIncarnation: "replay-runtime", ResourceType: "terminal", ResourceID: "terminal-old", Sequence: 10}
	if accepted, err := recorder.RecordAgentDurable(old); !accepted || err != nil {
		t.Fatal("first event", err)
	}
	fixture := &gelfFixture{conn: receiver}
	event := fixture.wait(t, func(e map[string]any) bool { return e["_action"] == old.Action })
	// A legitimate new event makes the previous global-total assertion fail.
	next := old
	next.Sequence++
	next.ResourceID = "terminal-new"
	if accepted, err := recorder.RecordAgentDurable(next); !accepted || err != nil {
		t.Fatal("new event", err)
	}
	assertGELFReplayIdentity(t, recorder, fixture, event)
}
