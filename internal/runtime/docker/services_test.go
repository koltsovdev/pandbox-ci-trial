package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	networktypes "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type serviceOutcomeEngine struct {
	engine
	serviceEngine
	inspectionErrors []error
	createErr        error
	createCalls      int
}

func (e *serviceOutcomeEngine) NetworkInspect(context.Context, string, client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	if len(e.inspectionErrors) == 0 {
		return client.NetworkInspectResult{}, errdefs.ErrNotFound
	}
	err := e.inspectionErrors[0]
	e.inspectionErrors = e.inspectionErrors[1:]
	return client.NetworkInspectResult{}, err
}

func (e *serviceOutcomeEngine) NetworkCreate(context.Context, string, client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	e.createCalls++
	return client.NetworkCreateResult{}, e.createErr
}

func TestServiceNetworkHTTP400ReportsOnlyRecognizedPoolExhaustion(t *testing.T) {
	for _, test := range []struct {
		name, body, reason string
		small              bool
	}{
		{"ordinary request with IPAM exhaustion", "all predefined address pools have been fully subnetted", "network_subnet_pool_exhausted", false},
		{"size-only request with IPAM exhaustion", "all predefined address pools have been fully subnetted", "network_subnet_pool_exhausted", true},
		{"ordinary request with other bad request", "private Docker detail: invalid bridge option", "invalid_runtime_spec", false},
		{"size-only request with other bad request", "private Docker detail: invalid bridge option", "invalid_runtime_spec", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var creates, inspections atomic.Int32
			requests := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/_ping"):
					w.Header().Set("API-Version", "1.52")
					_, _ = io.WriteString(w, "OK")
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/networks/pandbox-sandbox-a-services"):
					inspections.Add(1)
					w.WriteHeader(http.StatusNotFound)
				case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/networks/create"):
					if creates.Add(1) == 1 {
						body, _ := io.ReadAll(req.Body)
						requests <- body
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]string{"message": test.body})
				default:
					t.Errorf("unexpected Docker request: %s %s", req.Method, req.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer server.Close()
			t.Setenv("DOCKER_HOST", server.URL)
			t.Setenv("DOCKER_API_VERSION", "1.52")
			t.Setenv(resourceLabelsEnvironment, "")
			var logs bytes.Buffer
			runtime, err := Open("installation-a", slog.New(slog.NewJSONHandler(&logs, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Close()
			if test.small {
				runtime.serviceSubnetProof = ServiceSubnetConfirmed
			}
			ctx := appRuntime.WithProvisioningMetadata(t.Context(), appRuntime.ProvisioningMetadata{
				SessionID: "sandbox-a", OperationID: "operation-a", Step: "ensure_service_network", Attempt: 4, Generation: 2,
			})
			result, err := runtime.EnsureServiceNetwork(ctx, "sandbox-a", "operation-a", "fingerprint-a")
			if result.Outcome != appRuntime.OutcomeRejected || result.Reason != test.reason ||
				appRuntime.ProvisioningReason(err) != test.reason || !appRuntime.PermanentProvisioningError(err) ||
				creates.Load() != 1 || inspections.Load() != 1 || runtime.CheckAllocation() != nil ||
				(runtime.ServiceSubnetProof() == ServiceSubnetConfirmed) != test.small {
				t.Fatalf("result=%+v err=%v creates=%d inspections=%d allocation=%v", result, err, creates.Load(), inspections.Load(), runtime.CheckAllocation())
			}
			want := networktypes.CreateRequest{
				Name: "pandbox-sandbox-a-services", Driver: "bridge",
				Labels: runtime.resourceIdentityLabels("sandbox-a", serviceNetworkRole, "operation-a", "fingerprint-a"),
			}
			if test.small {
				want.IPAM = &networktypes.IPAM{Config: []networktypes.IPAMConfig{{Subnet: netip.MustParsePrefix("0.0.0.0/28")}}}
			}
			encoded, marshalErr := json.Marshal(want)
			if request := <-requests; marshalErr != nil || !bytes.Equal(request, encoded) {
				t.Fatalf("Docker payload = %s, want %s (%v)", request, encoded, marshalErr)
			}
			cause := errors.Unwrap(err)
			if strings.Contains(logs.String(), test.body) || strings.Contains(err.Error(), test.body) ||
				(cause != nil && strings.Contains(cause.Error(), test.body)) {
				t.Fatal("Docker returned text appeared in public diagnostics")
			}
			var classified map[string]any
			for _, record := range jsonLines(t, logs.Bytes()) {
				if record["event"] == "docker_service_network_create_rejected" {
					classified = record
				}
			}
			if test.reason == "network_subnet_pool_exhausted" {
				if classified["reason"] != test.reason || classified["http_status"] != float64(400) ||
					classified["session_id"] != "sandbox-a" || classified["operation_id"] != "operation-a" || classified["step"] != "ensure_service_network" {
					t.Fatalf("service network diagnostic = %v", classified)
				}
			} else if classified != nil {
				t.Fatalf("unrelated 400 was classified as exhaustion: %v", classified)
			}
		})
	}
}

func TestServiceNetworkReusesAndDeletesByLabelsRegardlessOfSubnet(t *testing.T) {
	engine := &subnetProbeEngine{networks: make(map[string]networktypes.Inspect)}
	runtime := &Runtime{engine: engine, installationID: "installation-a", serviceSubnetProof: ServiceSubnetConfirmed}
	name := serviceNetworkName("sandbox-a")
	labels := runtime.resourceIdentityLabels("sandbox-a", serviceNetworkRole, "operation-a", "fingerprint-a")
	engine.networks[name] = networktypes.Inspect{Network: networktypes.Network{
		Name: name, ID: name, Labels: labels,
		IPAM: networktypes.IPAM{Config: []networktypes.IPAMConfig{{Subnet: netip.MustParsePrefix("172.30.0.0/16")}}},
	}}
	result, err := runtime.EnsureServiceNetwork(t.Context(), "sandbox-a", "operation-a", "fingerprint-a")
	if err != nil || result.Outcome != appRuntime.OutcomeConfirmed || len(engine.requests) != 0 {
		t.Fatalf("reused network = %+v, %v, creates = %d", result, err, len(engine.requests))
	}
	network := engine.networks[name]
	network.IPAM.Config[0].Subnet = netip.MustParsePrefix("172.30.0.0/28")
	engine.networks[name] = network
	runtime.InvalidateCapabilities("")
	if proof := runtime.ServiceSubnetProof(); proof != serviceSubnetUnverified {
		t.Fatalf("proof after invalidation = %q, want %q", proof, serviceSubnetUnverified)
	}
	if err := runtime.DeleteServiceNetwork(t.Context(), "sandbox-a", "operation-a", "fingerprint-a"); err != nil || len(engine.networks) != 0 {
		t.Fatalf("delete = %v, remaining networks = %v", err, engine.networks)
	}
}

func TestEnsureServiceNetworkReportsDispatchCertainty(t *testing.T) {
	t.Run("fenced before create", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		engine := &serviceOutcomeEngine{}
		runtime := &Runtime{engine: engine, installationID: "installation-a"}
		result, err := runtime.EnsureServiceNetwork(ctx, "sandbox-a", "operation-a", "fingerprint-a")
		if err == nil || result.Outcome != appRuntime.OutcomeNotDispatched || engine.createCalls != 0 {
			t.Fatalf("result=%+v err=%v create calls=%d", result, err, engine.createCalls)
		}
	})

	t.Run("provider rejected exact create", func(t *testing.T) {
		engine := &serviceOutcomeEngine{inspectionErrors: []error{errdefs.ErrNotFound}, createErr: errdefs.ErrPermissionDenied}
		runtime := &Runtime{engine: engine, installationID: "installation-a"}
		result, err := runtime.EnsureServiceNetwork(context.Background(), "sandbox-a", "operation-a", "fingerprint-a")
		if err == nil || result.Outcome != appRuntime.OutcomeRejected || result.Reason != "permission_denied" || engine.createCalls != 1 {
			t.Fatalf("result=%+v err=%v create calls=%d", result, err, engine.createCalls)
		}
	})

	t.Run("ambiguous create remains unknown", func(t *testing.T) {
		engine := &serviceOutcomeEngine{inspectionErrors: []error{errdefs.ErrNotFound, errdefs.ErrNotFound}, createErr: errdefs.ErrUnavailable}
		runtime := &Runtime{engine: engine, installationID: "installation-a"}
		result, err := runtime.EnsureServiceNetwork(context.Background(), "sandbox-a", "operation-a", "fingerprint-a")
		if err == nil || result.Outcome != appRuntime.OutcomeUnknown || engine.createCalls != 1 {
			t.Fatalf("result=%+v err=%v create calls=%d", result, err, engine.createCalls)
		}
	})
}

type serviceProbeReadSignal struct {
	net.Conn
	entered chan struct{}
	once    sync.Once
}

func (c *serviceProbeReadSignal) Read(p []byte) (int, error) {
	c.once.Do(func() { close(c.entered) })
	return c.Conn.Read(p)
}

func TestServiceProbeCancellationClosesHijackedStream(t *testing.T) {
	clientConn, peer := net.Pipe()
	defer clientConn.Close()
	defer peer.Close()
	reader := &serviceProbeReadSignal{Conn: clientConn, entered: make(chan struct{})}
	runtime := &Runtime{installationID: "test-installation"}
	spec := appRuntime.ServiceResourceSpec{SessionID: "sandbox-a", OperationID: "op-a", SpecFingerprint: "spec-a", Manifest: environment.Service{ID: "redis", Version: "7.4.0", Image: "redis@sha256:abc", PlatformDigest: "sha256:abc"}}
	options := serviceContainerOptions(runtime, spec)
	engine := &failureEngine{containerLabels: options.Config.Labels, containerImage: "sha256:" + spec.Manifest.Image, attach: client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: clientConn, Reader: bufio.NewReader(reader)}}}
	runtime.engine = engine
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := runtime.ObserveServiceReady(ctx, spec); done <- err }()
	select {
	case <-reader.entered:
	case <-time.After(time.Second):
		t.Fatal("probe did not enter stream read")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled probe error = %v", err)
		}
	case <-time.After(time.Second):
		peer.Close()
		<-done
		t.Fatal("probe remained blocked after cancellation")
	}
	if len(engine.execCreate.Cmd) < 5 || engine.execCreate.Cmd[0] != "timeout" || engine.execCreate.Cmd[1] != "-k" || engine.execCreate.Cmd[2] != "1s" || engine.execCreate.Cmd[3] != "4s" {
		t.Fatalf("probe process has no bounded lifetime: %q", engine.execCreate.Cmd)
	}
}

// Between readiness checks the health observer confirms a running service
// without a docker exec, and starts a stopped one and reports it pending,
// as ObserveServiceReady does.
func TestObserveServiceRunningStartsAStoppedServiceWithoutItsCheck(t *testing.T) {
	runtime := &Runtime{installationID: "test-installation"}
	spec := appRuntime.ServiceResourceSpec{SessionID: "sandbox-a", OperationID: "op-a", SpecFingerprint: "spec-a", Manifest: environment.Service{ID: "mongo", Version: "7.0.30", Image: "mongo@sha256:abc", PlatformDigest: "sha256:abc"}}
	options := serviceContainerOptions(runtime, spec)
	running := true
	engine := &failureEngine{containerLabels: options.Config.Labels, containerImage: "sha256:" + spec.Manifest.Image, containerRunning: &running, startSetsRunning: true}
	runtime.engine = engine
	observed, err := runtime.ObserveServiceRunning(context.Background(), spec)
	if err != nil || observed.Outcome != appRuntime.OutcomeConfirmed || observed.ObservedAt.IsZero() || engine.execCreate.Cmd != nil || len(engine.containerEvents) != 0 {
		t.Fatalf("running service: %+v %v, exec %q, events %q", observed, err, engine.execCreate.Cmd, engine.containerEvents)
	}
	running = false
	observed, err = runtime.ObserveServiceRunning(context.Background(), spec)
	if err != nil || observed.Outcome != appRuntime.OutcomePending || !running || strings.Join(engine.containerEvents, ",") != "start" || engine.execCreate.Cmd != nil {
		t.Fatalf("stopped service: %+v %v, running %v, exec %q, events %q", observed, err, running, engine.execCreate.Cmd, engine.containerEvents)
	}
}

func TestServiceContainersHavePrivateResourcesAndExactFence(t *testing.T) {
	runtime := &Runtime{installationID: "installation-a"}
	workspace, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "sandbox-a", Image: "test"}, runtime.installationID)
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{"mongo", "postgres", "redis"} {
		spec := appRuntime.ServiceResourceSpec{SessionID: "sandbox-a", OperationID: "operation-a", SpecFingerprint: "fingerprint-a", Manifest: environment.Service{ID: service, Version: "4.4.29", Image: "registry.example/" + service + "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PlatformDigest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}
		created := serviceContainerOptions(runtime, spec)
		if created.HostConfig.CPUShares == 0 || created.HostConfig.CPUShares != workspace.HostConfig.CPUShares || created.HostConfig.NanoCPUs != 0 {
			t.Fatalf("%s must compete with the workspace at equal weight without a fixed quota: %+v", service, created.HostConfig.Resources)
		}
		if string(created.HostConfig.NetworkMode) != serviceNetworkName(spec.SessionID) || len(created.HostConfig.PortBindings) != 0 || len(created.HostConfig.Mounts) != 1 || created.HostConfig.Mounts[0].Source != serviceVolumeName(spec.SessionID, service) {
			t.Fatalf("%s resources are not scoped to the sandbox: %+v", service, created.HostConfig)
		}
		if created.HostConfig.Memory <= 0 || created.HostConfig.PidsLimit == nil || *created.HostConfig.PidsLimit <= 0 || created.HostConfig.LogConfig.Config["max-size"] == "" {
			t.Fatalf("%s resource budget is missing: %+v", service, created.HostConfig)
		}
		if err := runtime.verifyResourceLabels(created.Config.Labels, spec.SessionID, serviceRole, spec.OperationID, spec.SpecFingerprint); err != nil {
			t.Fatalf("%s exact labels: %v", service, err)
		}
		if !errors.Is(runtime.verifyResourceLabels(created.Config.Labels, "sandbox-b", serviceRole, spec.OperationID, spec.SpecFingerprint), appRuntime.ErrSandboxIdentityMismatch) {
			t.Fatal("another sandbox accepted a service")
		}
		if !errors.Is(runtime.verifyResourceLabels(created.Config.Labels, spec.SessionID, serviceRole, "new-operation", spec.SpecFingerprint), appRuntime.ErrSandboxIdentityMismatch) {
			t.Fatal("stale operation accepted a service")
		}
	}
}

func TestMongoReplicaReadinessUsesAdvertisedPrivateAlias(t *testing.T) {
	for version, shell := range map[string]string{"4.4.29": "mongo", "7.0.45": "mongosh", "8.0.34": "mongosh"} {
		command := serviceReadyCommand("mongo", version, "replica_set")
		if command[0] != shell || !strings.Contains(command[3], `host: "mongo:27017"`) || !strings.Contains(command[3], "replSetGetStatus: 1") || !strings.Contains(command[3], "replSetInitiate") || !strings.Contains(command[3], "isMaster") {
			t.Fatalf("Mongo %s replica readiness = %q", version, command)
		}
	}
}

// mongosh throws on a failed command, so a command outside try never reaches
// replSetInitiate on an uninitialized set (1326 D13).
func TestMongoReplicaReadinessCatchesEveryCommandFailure(t *testing.T) {
	script := mongoReplicaReadyScript(mongoReplicaMember)
	commands, guarded := strings.Count(script, "db.adminCommand("), strings.Count(script, "try { ")
	if commands != 3 || guarded != commands || strings.Contains(script, "rs.initiate") || !strings.Contains(script, "status.code !== 94") || !strings.Contains(script, "initiated.code !== 23") {
		t.Fatalf("replica readiness lets a command failure escape (commands=%d guarded=%d):\n%s", commands, guarded, script)
	}
}

func TestDeleteServiceContainerCleansAnonymousVolumesAfterExactFence(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		name := "owned"
		if foreign {
			name = "foreign"
		}
		t.Run(name, func(t *testing.T) {
			runtime := &Runtime{installationID: "installation-a"}
			spec := appRuntime.ServiceResourceSpec{SessionID: "sandbox-a", OperationID: "op-a", SpecFingerprint: "spec-a", Manifest: environment.Service{ID: "mongo", Image: "mongo@sha256:abc"}}
			labels := serviceContainerOptions(runtime, spec).Config.Labels
			if foreign {
				labels[installationLabel] = "installation-b"
			}
			engine := &failureEngine{containerLabels: labels, containerImage: "sha256:" + spec.Manifest.Image}
			runtime.engine = engine
			err := runtime.DeleteServiceContainer(context.Background(), spec)
			if foreign {
				if !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || len(engine.containerEvents) != 0 {
					t.Fatalf("foreign deletion: %v %v", err, engine.containerEvents)
				}
			} else if err != nil || !engine.removeOptions.RemoveVolumes || !engine.removeOptions.Force {
				t.Fatalf("owned cleanup: %v %+v", err, engine.removeOptions)
			}
		})
	}
}
