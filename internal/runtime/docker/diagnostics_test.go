package docker

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
	"github.com/moby/moby/client"
)

type diagnosticEngine struct {
	*retentionEngine
	createFailure, followupFailure error
}

func (e *diagnosticEngine) ExecCreate(ctx context.Context, id string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
	if e.createFailure != nil {
		e.containerInspectErr = e.followupFailure
		return client.ExecCreateResult{}, e.createFailure
	}
	return e.retentionEngine.ExecCreate(ctx, id, options)
}
func (e *diagnosticEngine) ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	panic("bridge diagnostics must not collect container output")
}
func diagnosticHello() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{InstallationID: "test-installation", SessionID: "session", Role: appRuntime.RoleWorkspace, Incarnation: "incarnation", Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), Capabilities: append(appRuntime.CurrentCapabilities(), "cgroup_v2", "cgroup_kill", "atomic_cgroup_launch"), VTProfile: appRuntime.VTProfileV1, ProcessProfile: &appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}}
}
func muxFrame(value any) []byte {
	var payload bytes.Buffer
	_ = runtimewire.WriteFrame(&payload, value)
	header := make([]byte, 8)
	header[0] = 1
	binary.BigEndian.PutUint32(header[4:], uint32(payload.Len()))
	return append(header, payload.Bytes()...)
}
func diagnosticPacket(t *testing.T, receiver *net.UDPConn) map[string]any {
	t.Helper()
	_ = receiver.SetReadDeadline(time.Now().Add(3 * time.Second))
	packet := make([]byte, 65536)
	n, _, err := receiver.ReadFromUDP(packet)
	if err != nil {
		t.Fatal(err)
	}
	raw := packet[:n]
	if bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		reader, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		raw, err = io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("invalid serialized GELF: %v", err)
	}
	if strings.Contains(string(raw), "PRIVATE_CANARY") {
		t.Fatal("secret reached GELF")
	}
	return result
}
func TestOpenAgentFailuresSurviveProductionGELF(t *testing.T) {
	receiver, listenErr := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if listenErr != nil {
		t.Fatal(listenErr)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, logErr := observability.NewLogging(observability.LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager"}, &local)
	if logErr != nil {
		t.Fatal(logErr)
	}
	defer exporter.Close()
	cases := []struct{ name, operation, reason, cause string }{
		{"inspect", "docker_container_inspect", "container_inspect_failed", "unclassified"},
		{"managed", "container_managed_validation", "container_not_managed", "unclassified"},
		{"installation", "container_installation_validation", "installation_mismatch", "unclassified"},
		{"role", "container_role_validation", "container_role_unknown", "unclassified"},
		{"identity", "bridge_container_identity", "container_identity_mismatch", "unclassified"},
		{"incomplete", "bridge_expected_identity", "expected_identity_incomplete", "unclassified"},
		{"protocol", "bridge_runtime_protocol", "runtime_protocol_incompatible", "unclassified"},
		{"contract", "bridge_runtime_contract", "runtime_contract_incompatible", "unclassified"},
		{"create", "docker_exec_create", "exec_create_failed", "unclassified"},
		{"create_and_inspect", "docker_exec_create", "exec_create_failed", "unclassified"},
		{"attach", "docker_exec_attach", "exec_attach_failed", "unclassified"},
		{"eof", "runtime_hello_receive", "hello_receive_failed", "eof"},
		{"malformed", "runtime_hello_decode", "hello_decode_failed", "json_syntax"},
		{"hello_identity", "runtime_hello_identity", "hello_identity_mismatch", "unclassified"},
		{"hello_capability", "runtime_hello_capability", "hello_capability_missing", "unclassified"},
		{"hello_protocol", "runtime_hello_contract", "hello_contract_incompatible", "unclassified"},
		{"authority_reject", "authority_claim_response", "authority_rejected", "unclassified"},
		{"authority_invalid", "authority_claim_response", "authority_rejected", "unclassified"},
		{"authority_receive", "authority_claim_receive", "authority_receive_failed", "eof"},
		{"authority_send", "authority_claim_send", "authority_send_failed", "unclassified"},
		{"cancel", "bridge_fence", "request_canceled", "canceled"},
		{"fence", "bridge_fence", "mutation_fenced", "canceled"},
		{"timeout", "runtime_hello_receive", "hello_receive_failed", "deadline_exceeded"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			base, expected := ownedRetentionEngine()
			base.containerLabels[runtimeContractLabel] = appRuntime.CurrentContractDigest()
			engine := &diagnosticEngine{retentionEngine: base}
			r := &Runtime{engine: engine, installationID: "test-installation"}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			origin := errors.New("PRIVATE_CANARY https://user:PRIVATE_CANARY@host/auth.json?token=PRIVATE_CANARY")
			switch test.name {
			case "inspect":
				engine.containerInspectErr = errdefs.ErrUnavailable.WithMessage(origin.Error())
			case "managed":
				engine.containerLabels[managedLabel] = "false"
			case "installation":
				engine.containerLabels[installationLabel] = "PRIVATE_CANARY"
			case "role":
				engine.containerLabels[roleLabel] = "PRIVATE_CANARY"
			case "identity":
				engine.containerLabels[sessionLabel] = "PRIVATE_CANARY"
			case "incomplete":
				expected.SessionID = ""
			case "protocol":
				engine.containerLabels[runtimeProtocolLabel] = "old"
			case "contract":
				engine.containerLabels[runtimeContractLabel] = "old"
			case "create":
				engine.createFailure = fmt.Errorf("PRIVATE_CANARY: %w", &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED})
			case "create_and_inspect":
				engine.createFailure = origin
				engine.followupFailure = context.DeadlineExceeded
			case "attach":
				engine.attachErr = origin
			case "cancel":
				cancel()
			case "fence":
				fence, stop := context.WithCancel(context.Background())
				stop()
				r.mutationCtx = fence
			default:
				left, right := net.Pipe()
				t.Cleanup(func() { left.Close(); right.Close() })
				engine.attach = client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: left, Reader: bufio.NewReader(left)}}
				hello := diagnosticHello()
				if test.name == "hello_identity" {
					hello.SessionID = "PRIVATE_CANARY"
				}
				if test.name == "hello_capability" {
					hello.Capabilities = nil
				}
				if test.name == "hello_protocol" {
					hello.Protocol = "PRIVATE_CANARY"
				}
				if strings.HasPrefix(test.name, "authority_") {
					r.SetManagerAuthorityProvider(func() appRuntime.ManagerAuthority {
						return appRuntime.ManagerAuthority{Generation: 7, Revision: 1, NotAfter: time.Now().Add(time.Second)}
					})
				}
				go func() {
					switch test.name {
					case "eof":
						right.Close()
						return
					case "timeout":
						<-ctx.Done()
						return
					case "malformed":
						raw := []byte(`{"PRIVATE_CANARY":`)
						frame := make([]byte, 12)
						frame[0] = 1
						binary.BigEndian.PutUint32(frame[4:], uint32(4+len(raw)))
						binary.BigEndian.PutUint32(frame[8:], uint32(len(raw)))
						_, _ = right.Write(append(frame, raw...))
						return
					}
					_, _ = right.Write(muxFrame(struct {
						Type string `json:"type"`
						appRuntime.AgentIdentity
					}{"agent_hello", hello}))
					if test.name == "authority_send" {
						right.Close()
						return
					}
					if strings.HasPrefix(test.name, "authority_") {
						var request map[string]any
						if runtimewire.ReadFrame(right, &request) != nil {
							return
						}
						if test.name == "authority_receive" {
							right.Close()
							return
						}
						code := "stale_manager"
						if test.name == "authority_invalid" {
							code = "invalid_authority"
						}
						_, _ = right.Write(muxFrame(map[string]any{"type": "error", "request_id": request["request_id"], "code": code, "message": origin.Error()}))
					}
				}()
			}
			_, err := r.OpenAgent(ctx, expected)
			if err == nil {
				t.Fatal("expected failure")
			}
			if test.name == "create_and_inspect" && (!errors.Is(err, origin) || !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatal("joined causes lost")
			}
			if test.name == "create" && !errors.Is(err, syscall.ECONNREFUSED) {
				t.Fatal("syscall cause lost")
			}
			if test.name == "authority_reject" {
				var agent *appRuntime.AgentError
				if !errors.As(err, &agent) || agent.Code != "stale_manager" {
					t.Fatal("authority response code lost")
				}
			}
			logger.LogAttrs(context.Background(), slog.LevelWarn, "Codex bridge failure", append([]slog.Attr{slog.String("event", "codex_owner_read")}, diagnostics.ErrorAttrs(err)...)...)
			event := diagnosticPacket(t, receiver)
			for key, want := range map[string]any{"_failure_operation": test.operation, "_failure_reason": test.reason, "_cause_code": test.cause} {
				if event[key] != want {
					t.Fatalf("%s=%v want=%v event=%v", key, event[key], want, event)
				}
			}
			var chain struct{ Causes []map[string]any }
			packed, _ := event["_cause_chain"].(string)
			if err := json.Unmarshal([]byte(packed), &chain); err != nil {
				t.Fatalf("invalid GELF cause_chain: %v", err)
			}
			if event["_error_type"] == nil || len(chain.Causes) < 2 || chain.Causes[1]["error_type"] == nil {
				t.Fatal("concrete cause types missing")
			}
			if test.name == "create_and_inspect" {
				found := false
				for _, cause := range chain.Causes {
					if cause["failure_operation"] == "docker_container_inspect" {
						found = true
					}
				}
				if !found {
					t.Fatal("secondary inspect failure operation lost")
				}
			}
			if strings.Contains(local.String(), "PRIVATE_CANARY") {
				t.Fatal("secret reached local production handler")
			}
			t.Logf("operation=%v reason=%v cause=%v type=%v", event["_failure_operation"], event["_failure_reason"], event["_cause_code"], event["_error_type"])
		})
	}
}
