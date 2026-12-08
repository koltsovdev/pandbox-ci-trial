//go:build e2e

package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/moby/moby/client"
)

// This test-only boundary lets an external consumer exercise the real public
// API without importing its private implementation into Core. Control stays in
// the fixture process and is never installed in a manager binary.
type e2eSwappableHandler struct {
	mu      sync.RWMutex
	handler http.Handler
}

func (s *e2eSwappableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	h := s.handler
	s.mu.RUnlock()
	h.ServeHTTP(w, r)
}
func (s *e2eSwappableHandler) replace(h http.Handler) { s.mu.Lock(); s.handler = h; s.mu.Unlock() }

func runExternalAPIConsumer(t *testing.T, parent context.Context, origin, token string, store *mongodb.Store, sessions *session.Service, runtime *dockerRuntime.Runtime, boundary *e2eCodexLoginBoundary, reconfigure func(int) error) {
	t.Helper()
	setup, setupCancel := context.WithTimeout(parent, 10*time.Second)
	callbackHost, disconnectCallbackNetwork := attachConsumerCallbackNetwork(t, setup)
	setupCancel()
	defer disconnectCallbackNetwork()
	source, err := os.ReadFile(os.Getenv("PANDBOX_TEST_EXTERNAL_PROVIDER_SOURCE"))
	if err != nil {
		t.Fatal(err)
	}
	controlSecret := appRuntime.NewRequestID("fixture-control")
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if r.Header.Get("Authorization") != "Bearer "+controlSecret {
			http.Error(w, "fixture authorization required", 403)
			return
		}
		var input struct {
			SessionID   string `json:"session_id"`
			ExecutionID string `json:"execution_id"`
			Operation   string `json:"operation"`
			Turn        string `json:"turn"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input) != nil {
			http.Error(w, "invalid fixture request", 400)
			return
		}
		if input.Operation == "restart" || input.Operation == "restart-service" {
			limit := 2
			if input.Operation == "restart-service" {
				limit = 1
			}
			if err := reconfigure(limit); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			return
		}
		record, err := sessions.Get(ctx, "owner", input.SessionID)
		if err != nil || record.LaunchMode != session.LaunchHeadless || !record.IsReadyForWork() {
			http.Error(w, "fixture requires a ready headless sandbox", 409)
			return
		}
		sandbox := appRuntime.Sandbox{ContainerID: record.ContainerID, SessionID: record.ID, Role: appRuntime.RoleWorkspace, RuntimeIncarnation: record.RuntimeIncarnation}
		switch input.Operation {
		case "lose-runtime":
			// The ordinary lifecycle controller observes this confirmed loss and
			// projects it through Core; no Ready or execution state is injected.
			if _, err := boundary.docker.ContainerKill(ctx, record.ContainerID, client.ContainerKillOptions{Signal: "SIGKILL"}); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		case "prepare-claude":
			if err = prepareClaudeConsumer(ctx, runtime, boundary, record); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		case "release-claude", "inspect-claude":
			state, controlErr := controlClaudeConsumerProvider(ctx, runtime, sandbox, input.Operation, input.Turn)
			if controlErr != nil {
				http.Error(w, controlErr.Error(), 500)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(state)
			return
		case "prepare":
			original, readErr := appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"node", "-e", `process.stdout.write(require('node:fs').readFileSync('/home/sandbox/.codex/config.toml','utf8'))`}, WorkingDir: "/workspace/repo", Timeout: 5 * time.Second})
			if readErr != nil || original.ExitCode != 0 {
				http.Error(w, "Core policy config could not be read", 500)
				return
			}
			config, configErr := externalConsumerProviderConfig(string(original.Stdout))
			if configErr != nil {
				http.Error(w, configErr.Error(), 500)
				return
			}
			if err = runtime.PutFile(ctx, sandbox, "/home/sandbox/.codex/config.toml", []byte(config), 0600); err == nil {
				var result client.ExecCreateResult
				result, err = boundary.docker.ExecCreate(ctx, record.ContainerID, client.ExecCreateOptions{User: "root", Env: []string{"E2E_ACCESS=" + boundary.access}, Cmd: []string{"node", "-e", string(source)}})
				if err == nil {
					_, err = boundary.docker.ExecStart(ctx, result.ID, client.ExecStartOptions{Detach: true})
				}
			}
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		case "facts", "release", "arm":
			script := `(async()=>{const fs=require('node:fs');let backgroundServer={reachable:false,status:0,pid:0,error:''};if(fs.existsSync('/tmp/pandbox-consumer-background-server.pid'))backgroundServer.pid=Number(fs.readFileSync('/tmp/pandbox-consumer-background-server.pid','utf8'));try{const response=await fetch('http://127.0.0.1:18083/health');backgroundServer.status=response.status;backgroundServer.reachable=response.status===200&&backgroundServer.pid>0&&(await response.text())==='consumer-background-server-ok:'+backgroundServer.pid;if(!backgroundServer.reachable)backgroundServer.error='unexpected_response'}catch(error){backgroundServer.error=error.code||error.name||'fetch_failed'};console.log(JSON.stringify({edits:fs.existsSync('consumer-count')?fs.readFileSync('consumer-count','utf8').trim():'',network_tokens:fs.existsSync('/tmp/pandbox-consumer-network.json')?JSON.parse(fs.readFileSync('/tmp/pandbox-consumer-network.json','utf8')):[],provider_state:fs.existsSync('/tmp/pandbox-consumer-provider-state.json')?JSON.parse(fs.readFileSync('/tmp/pandbox-consumer-provider-state.json','utf8')):{},background_server:backgroundServer}))})().catch(()=>process.exit(1));`
			if input.Operation == "release" {
				script = `require('node:http').get('http://127.0.0.1:18082/control/release',r=>{r.resume();r.on('end',()=>process.exit(r.statusCode===200?0:1))}).on('error',()=>process.exit(1))`
			} else if input.Operation == "arm" {
				script = `require('node:http').get('http://127.0.0.1:18082/control/arm',r=>{r.resume();r.on('end',()=>process.exit(r.statusCode===200?0:1))}).on('error',()=>process.exit(1))`
			}
			result, runErr := appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"node", "-e", script}, WorkingDir: "/workspace/repo", Timeout: 5 * time.Second})
			if runErr != nil || result.ExitCode != 0 {
				http.Error(w, fmt.Sprint("fixture command failed: ", runErr), 500)
				return
			}
			if input.Operation == "facts" {
				var facts map[string]any
				if err := json.Unmarshal([]byte(result.Stdout), &facts); err != nil {
					http.Error(w, "invalid facts", 500)
					return
				}
				facts["container_id"] = record.ContainerID
				facts["runtime_incarnation"] = record.RuntimeIncarnation
				if input.ExecutionID != "" {
					execution, lookupErr := store.ExecutionByID(ctx, input.ExecutionID)
					if lookupErr != nil {
						http.Error(w, "execution missing", 500)
						return
					}
					facts["payload_pid"] = execution.PayloadPID
					facts["execution_id"] = execution.ID
				}
				json.NewEncoder(w).Encode(facts)
				return
			}
		default:
			http.Error(w, "unknown fixture operation", 400)
			return
		}
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}))
	defer control.Close()
	// Publish synthetic subscription credentials through the real projection.
	if err := runtime.PublishClaudeAuth(parent, os.Getenv("PANDBOX_TEST_WORKSPACE_IMAGE"), "owner", 1, []byte("pandbox-consumer-fixture"), appRuntime.DefaultClaudeContextSettings()); err != nil {
		t.Fatal(err)
	}
	runExternalServiceConsumer(t, parent, origin, token, callbackHost, control.URL, controlSecret, reconfigure)
	// The two execution consumers, Claude cancellation and cross-sandbox
	// messaging share a 300s budget after the service consumer. Each has
	// up to 145s. The messaging case uses three sandboxes, two with messaging enabled.
	ctx, cancel := context.WithTimeout(parent, 300*time.Second)
	defer cancel()
	for _, scenario := range []string{"TestV1HeadlessConsumer", "TestV1ClaudeConsumer", "TestV1ConversationCancel", "TestV1SandboxMessenger"} {
		command := exec.CommandContext(ctx, os.Getenv("PANDBOX_TEST_EXTERNAL_API_CONSUMER"), "-test.v", "-test.run", "^"+scenario+"$", "-test.timeout=145s")
		command.Env = append(os.Environ(), "PANDBOX_CONSUMER_ORIGIN="+origin, "PANDBOX_CONSUMER_CALLBACK_HOST="+callbackHost, "PANDBOX_CONSUMER_TOKEN="+token, "PANDBOX_CONSUMER_CONTROL="+control.URL, "PANDBOX_CONSUMER_CONTROL_TOKEN="+controlSecret)
		command.Stdout = os.Stdout
		command.Stderr = os.Stderr
		if err := command.Run(); err != nil {
			t.Fatalf("external API consumer failed: %v", err)
		}
	}
	t.Log("external-headless-consumer-real-cli: PASS")
	t.Log("external-claude-consumer-real-cli: PASS")
	t.Log("external-conversation-smoke-real-cli: PASS")
	t.Log("external-conversation-cancel-real-cli: PASS")
	t.Log("external-sandbox-messenger-real-cli: PASS")
}

// A private fixture may supply a service consumer that runs at a lower
// admission limit. The exported test runner has no knowledge of its protocol.
func runExternalServiceConsumer(t *testing.T, parent context.Context, origin, token, callbackHost, controlURL, controlSecret string, reconfigure func(int) error) {
	t.Helper()
	binary := os.Getenv("PANDBOX_TEST_EXTERNAL_SERVICE_CONSUMER")
	if binary == "" {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 115*time.Second)
	defer cancel()
	if err := reconfigure(1); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, binary, "-test.v", "-test.run="+os.Getenv("PANDBOX_TEST_EXTERNAL_SERVICE_SCENARIO"), "-test.timeout=110s")
	command.Env = append(os.Environ(), "PANDBOX_CONSUMER_ORIGIN="+origin, "PANDBOX_CONSUMER_CALLBACK_HOST="+callbackHost, "PANDBOX_CONSUMER_TOKEN="+token, "PANDBOX_CONSUMER_CONTROL="+controlURL, "PANDBOX_CONSUMER_CONTROL_TOKEN="+controlSecret)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if os.Getenv("PANDBOX_TEST_EXTERNAL_SERVICE_SCENARIO") == "" {
		t.Fatal("external service consumer scenario is required")
	}
	if err := command.Run(); err != nil {
		t.Fatalf("external service consumer: %v", err)
	}
	if err := reconfigure(2); err != nil {
		t.Fatal(err)
	}
}

func attachConsumerCallbackNetwork(t *testing.T, ctx context.Context) (string, func()) {
	t.Helper()
	containerName, err := os.Hostname()
	if err != nil {
		t.Fatalf("read external consumer container identity: %v", err)
	}
	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-e2e-callback"))
	if err != nil {
		t.Fatalf("create Docker client for callback network: %v", err)
	}
	connectedByTest := false
	containerID := containerName
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			if connectedByTest {
				cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				defer stop()
				if _, err := docker.NetworkDisconnect(cleanupCtx, "bridge", client.NetworkDisconnectOptions{Container: containerID}); err != nil {
					t.Errorf("disconnect external consumer from Sandbox callback bridge: %v", err)
				}
			}
			_ = docker.Close()
		})
	}
	t.Cleanup(cleanup)
	container, err := docker.ContainerInspect(ctx, containerName, client.ContainerInspectOptions{})
	if err != nil || container.Container.ID == "" {
		t.Fatalf("inspect external consumer container: %v", err)
	}
	containerID = container.Container.ID
	network, err := docker.NetworkInspect(ctx, "bridge", client.NetworkInspectOptions{})
	if err != nil {
		t.Fatalf("inspect Sandbox callback bridge: %v", err)
	}
	_, connected := network.Network.Containers[container.Container.ID]
	if !connected {
		if _, err := docker.NetworkConnect(ctx, network.Network.ID, client.NetworkConnectOptions{Container: container.Container.ID}); err != nil {
			t.Fatalf("connect external consumer to Sandbox callback bridge: %v", err)
		}
		connectedByTest = true
		network, err = docker.NetworkInspect(ctx, network.Network.ID, client.NetworkInspectOptions{})
		if err != nil {
			t.Fatalf("inspect connected Sandbox callback bridge: %v", err)
		}
	}
	endpoint, connected := network.Network.Containers[container.Container.ID]
	if !connected || !endpoint.IPv4Address.IsValid() || !endpoint.IPv4Address.Addr().Is4() {
		t.Fatalf("external consumer has no IPv4 address on Sandbox callback bridge: %+v", endpoint)
	}
	callbackHost := endpoint.IPv4Address.Addr().String()
	return callbackHost, cleanup
}

func externalConsumerProviderConfig(original string) (string, error) {
	if !strings.Contains(original, `sandbox_mode = "danger-full-access"`) || !strings.Contains(original, `approval_policy = "never"`) {
		return "", fmt.Errorf("fixture refused a missing explicitly requested Core policy")
	}
	// Full access adds a [notice] table. Root routing keys must precede the
	// original config, or TOML would silently place them inside that table.
	// A fixture-only threshold lets provider-reported usage trigger Codex's real
	// automatic compaction without relying on a long conversation.
	return "cli_auth_credentials_store=\"file\"\nchatgpt_base_url=\"http://127.0.0.1:18082\"\nmodel_provider=\"fixture\"\nmodel_auto_compact_token_limit=8192\n" + original + "\n[model_providers.fixture]\nname=\"Local acceptance fixture\"\nbase_url=\"http://127.0.0.1:18082/v1\"\nwire_api=\"responses\"\nrequires_openai_auth=true\nsupports_websockets=false\n", nil
}
func TestExternalConsumerRoutingPreservesSandboxPolicy(t *testing.T) {
	original := "check_for_update_on_startup = false\nsandbox_mode = \"danger-full-access\"\napproval_policy = \"never\"\n\n[notice]\nhide_full_access_warning = true\n"
	configured, err := externalConsumerProviderConfig(original)
	if err != nil || !strings.Contains(configured, original) || strings.Contains(configured, "workspace-write") {
		t.Fatal("provider fixture changed Core policy", err)
	}
	root := strings.SplitN(configured, "[notice]", 2)[0]
	for _, key := range []string{`model_provider="fixture"`, `chatgpt_base_url="http://127.0.0.1:18082"`, `cli_auth_credentials_store="file"`, `model_auto_compact_token_limit=8192`} {
		if !strings.Contains(root, key) || strings.Count(configured, key) != 1 {
			t.Fatalf("fixture routing key is not a unique root setting: %s", key)
		}
	}
	if _, err := externalConsumerProviderConfig("sandbox_mode=\"workspace-write\""); err == nil {
		t.Fatal("fixture silently widened an explicit restricted policy")
	}
}
