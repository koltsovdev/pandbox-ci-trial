//go:build e2e

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Run in the existing isolated API process: these provider fixtures change
// DOCKER_HOST and must not change the primary browser/headless process.
func TestProvisioningProxyContract(t *testing.T) {
	workspace, base := os.Getenv("PANDBOX_TEST_WORKSPACE_IMAGE"), os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if os.Getenv("MONGO_TEST_URI") == "" || workspace == "" || base == "" || os.Getenv("PANDBOX_TEST_SERVICE_IMAGE") == "" || os.Getenv("PANDBOX_TEST_SERVICE_PLATFORM_DIGEST") == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("required provider E2E inputs are missing")
		}
		t.Skip("MongoDB and prepared workspace/service images are required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	baseImage := e2eLocalImage(t, ctx, base)
	resolution := readyWorkspaceResolutionE2E(t, ctx, baseImage.ImageID, workspace)
	resolution.Services = []environment.Service{{ID: "mongo", Version: "7", Image: os.Getenv("PANDBOX_TEST_SERVICE_IMAGE"), PlatformDigest: os.Getenv("PANDBOX_TEST_SERVICE_PLATFORM_DIGEST"), MongoMode: "standalone"}}
	runProvisioningProxyFaults(t, resolution)
}

// Reuse the environment family's prepared immutable workspace/service images.
// Faults change the actual provider policy; the production lifecycle/Mongo CAS
// remain responsible for all service creation, terminal outcomes and cleanup.
func runProvisioningProxyFaults(t *testing.T, resolution environment.Resolution) {
	t.Helper()
	direct, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, networks := range []string{"0", "1"} {
		t.Run("provisioning_proxy_networks_"+networks, func(t *testing.T) {
			// Each scenario owns its deadline; previous scenarios cannot consume it.
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			nonce := fmt.Sprintf("%d", time.Now().UnixNano())
			name := "pandbox-deny-" + nonce
			start := func(volumes string) string {
				created, err := direct.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: &containertypes.Config{Image: "ghcr.io/tecnativa/docker-socket-proxy:v0.5.0@sha256:1f5038b54f06c3e18422902cf00ba21803d1c97805aae032e5e6673d532d3459", Env: []string{"CONTAINERS=1", "INFO=1", "IMAGES=1", "EXEC=1", "POST=1", "ALLOW_START=1", "NETWORKS=" + networks, "VOLUMES=" + volumes}, Labels: ciResourceLabels(t)}, HostConfig: &containertypes.HostConfig{NetworkMode: containertypes.NetworkMode("container:" + host), Binds: []string{"/var/run/docker.sock:/var/run/docker.sock:ro"}}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := direct.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
					t.Fatal(err)
				}
				probe, err := client.New(client.WithHost("tcp://127.0.0.1:2375"))
				if err != nil {
					t.Fatal(err)
				}
				defer probe.Close()
				until := time.Now().Add(5 * time.Second)
				for {
					if _, err := probe.Ping(ctx, client.PingOptions{}); err == nil {
						break
					}
					if time.Now().After(until) {
						t.Fatal("fault proxy did not become Ping-healthy")
					}
					time.Sleep(100 * time.Millisecond)
				}
				return created.ID
			}
			proxy := start("0")
			defer func() {
				_, _ = direct.ContainerRemove(context.Background(), proxy, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
			}()
			t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:2375")
			parsed, err := url.Parse(os.Getenv("MONGO_TEST_URI"))
			if err != nil {
				t.Fatal(err)
			}
			parsed.Path = "/provision_fault_" + nonce
			store, err := mongodb.Open(ctx, parsed.String())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close(context.Background())
			defer func() {
				db, err := mongo.Connect(options.Client().ApplyURI(parsed.String()))
				if err == nil {
					_ = db.Database(strings.TrimPrefix(parsed.Path, "/")).Drop(context.Background())
					_ = db.Disconnect(context.Background())
				}
			}()
			installation, err := store.InstallationID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := dockerRuntime.Open(installation, slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Close()
			// Ping succeeds while an actual service permission is missing.
			if err := runtime.VerifyCapabilities(ctx, os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")); !errdefs.IsPermissionDenied(err) {
				t.Fatalf("denied capabilities accepted: %v", err)
			}
			if !errors.Is(runtime.CheckAllocation(), appRuntime.ErrRuntimeCapabilityUnavailable) {
				t.Fatal("missing capability accepted allocation")
			}
			now := time.Now().UTC()
			id := "fault-" + nonce
			record := session.Record{ID: id, OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: id, RequestFingerprint: strings.Repeat("a", 64), Status: session.StateProvisioning, SandboxImage: resolution.WorkspaceImage, Environment: &resolution, Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
			record.Lifecycle.Provision.Step = session.StepEnsureServiceNetwork
			record.Lifecycle.Provision.Spec = session.FrozenProvisionSpec{Version: 1, BaseImage: resolution.WorkspaceImage, Environment: &resolution, Fingerprint: strings.Repeat("b", 64), Tools: []session.Tool{}}
			for _, service := range resolution.Services {
				record.Lifecycle.Provision.Spec.ServiceSteps = append(record.Lifecycle.Provision.Spec.ServiceSteps, session.FrozenServiceStep{ID: service.ID})
			}
			if _, out, err := store.InsertSessionIntentRecord(ctx, record, 0); err != nil || out != session.LifecycleApplied {
				t.Fatal(out, err)
			}
			controller, err := session.NewController(t.Context(), 1, store, runtime, runtime, e2eProvisioner{runtime}, e2eImages{resolution.WorkspaceImage}, session.DefaultControllerConfig(), slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			failed, err := controller.DriveAccepted(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if failed.Status != session.StateFailed || failed.Lifecycle.Retry.Reason != "permission_denied" || failed.ContainerID != "" || !failed.CleanupPending {
				t.Fatalf("403 provisioning outcome %+v", failed)
			}
			if networks == "1" {
				if _, err := direct.NetworkInspect(ctx, "pandbox-"+id+"-services", client.NetworkInspectOptions{}); err != nil {
					t.Fatal("partial network not created", err)
				}
			}
			if _, err := direct.ContainerRemove(ctx, proxy, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
				t.Fatal(err)
			}
			networks = "1"
			proxy = start("1")
			if err := runtime.VerifyCapabilities(ctx, os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")); err != nil {
				t.Fatalf("permission recovery/probe cleanup failed %v", err)
			}
			controller.Start()
			defer controller.Close()
			controller.Notify(id)
			until := time.Now().Add(8 * time.Second)
			for {
				cleaned, err := store.SessionByID(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if !cleaned.CleanupPending {
					if cleaned.Status != session.StateFailed {
						t.Fatal("cleanup restarted provisioning")
					}
					break
				}
				if time.Now().After(until) {
					t.Fatal("partial cleanup did not recover")
				}
				time.Sleep(100 * time.Millisecond)
			}
			if _, err := direct.NetworkInspect(ctx, "pandbox-"+id+"-services", client.NetworkInspectOptions{}); !errdefs.IsNotFound(err) {
				t.Fatal("own service network remains", err)
			}
			controller.Close()
			if strings.HasSuffix(t.Name(), "networks_1") {
				// The healthy boundary uses the same prepared inputs, without another build.
				t.Run("mongo_sandbox", func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
					defer cancel()
					runPreparedMongoSandbox(t, ctx, runtime, store, resolution)
				})
			}
			t.Run("ambiguous_create", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer cancel()
				runAmbiguousServiceCreate(t, ctx, direct, runtime, store, record)
			})
			t.Log("provisioning-proxy-denial: PASS; healthy proxy denied actual capabilities; accepted operation failed once; empty-workspace resource debt cleaned after recovery")
		})
	}
}

func runAmbiguousServiceCreate(t *testing.T, ctx context.Context, direct *client.Client, good *dockerRuntime.Runtime, store *mongodb.Store, original session.Record) {
	id := original.ID + "-late"
	neighbor := id + "-neighbor"
	if _, err := good.EnsureServiceNetwork(ctx, neighbor, "neighbor-operation", "neighbor-fingerprint"); err != nil {
		t.Fatal(err)
	}
	defer good.DeleteServiceNetwork(context.Background(), neighbor, "neighbor-operation", "neighbor-fingerprint")
	upstream, proxyTransport := dockerProxyUpstream(t)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	if proxyTransport != nil {
		proxy.Transport = proxyTransport
	}
	var creates atomic.Int32
	var reveal atomic.Bool
	var observations atomic.Int32
	var observationFailures atomic.Int32
	proxy.ModifyResponse = func(response *http.Response) error {
		if response.Request.Method == http.MethodPost && strings.HasSuffix(response.Request.URL.Path, "/networks/create") {
			creates.Add(1)
			response.Body.Close()
			return errors.New("fixture lost committed Create response")
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		connection, _, e := w.(http.Hijacker).Hijack()
		if e == nil {
			connection.Close()
		}
	}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "pandbox-"+id+"-services") && !reveal.Load() {
			switch observations.Add(1) {
			case 1:
				// The preflight read must confirm absence before Create is sent.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"message":"fixture confirms network is absent before Create"}`)
				return
			case 2:
				// Lose the Create reply, then fail the first read-back observation.
				observationFailures.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"message":"injected service-network observation failure"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(404)
			fmt.Fprint(w, `{"message":"fixture read has not observed the late resource"}`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer fixture.Close()
	previous := os.Getenv("DOCKER_HOST")
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(fixture.URL, "http://"))
	defer os.Setenv("DOCKER_HOST", previous)
	installation, err := store.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dockerRuntime.Open(installation, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	now := time.Now().UTC()
	record := original
	record.ID = id
	record.IdempotencyKey = id
	record.Lifecycle = session.NewLifecycle(id, now)
	record.Lifecycle.Provision.Deadline = now.Add(2 * time.Second)
	record.Lifecycle.Provision.Step = session.StepEnsureServiceNetwork
	record.Lifecycle.Provision.Spec = original.Lifecycle.Provision.Spec
	record.ContainerID = ""
	record.Status = session.StateProvisioning
	record.CleanupPending = false
	record.CreatedAt = now
	record.UpdatedAt = now
	record.Lifecycle.Provision.Spec.ServiceSteps = append([]session.FrozenServiceStep(nil), original.Lifecycle.Provision.Spec.ServiceSteps...)
	for i := range record.Lifecycle.Provision.Spec.ServiceSteps {
		record.Lifecycle.Provision.Spec.ServiceSteps[i] = session.FrozenServiceStep{ID: record.Lifecycle.Provision.Spec.ServiceSteps[i].ID}
	}
	if _, out, err := store.InsertSessionIntentRecord(ctx, record, 0); err != nil || out != session.LifecycleApplied {
		t.Fatal(out, err)
	}
	controller, err := session.NewController(ctx, 2, store, runtime, runtime, e2eProvisioner{runtime}, e2eImages{record.SandboxImage}, session.DefaultControllerConfig(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	pending, err := controller.DriveAccepted(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Lifecycle.Provision.UncertainStep != session.StepEnsureServiceNetwork || creates.Load() != 1 || observationFailures.Load() != 1 {
		t.Fatalf("lost Create/failed observation was not retained: step=%q creates=%d failures=%d", pending.Lifecycle.Provision.UncertainStep, creates.Load(), observationFailures.Load())
	}
	if _, err := direct.NetworkInspect(ctx, "pandbox-"+id+"-services", client.NetworkInspectOptions{}); err != nil {
		t.Fatal("real late network missing", err)
	}
	time.Sleep(time.Until(record.Lifecycle.Provision.Deadline) + 100*time.Millisecond)
	failed, err := controller.DriveAccepted(ctx, id)
	if err != nil || failed.Status != session.StateFailed || !failed.CleanupPending || creates.Load() != 1 {
		t.Fatalf("ambiguous budget failure %+v %v creates=%d", failed, err, creates.Load())
	}
	reveal.Store(true)
	controller.Start()
	controller.Notify(id)
	until := time.Now().Add(8 * time.Second)
	for {
		cleaned, err := store.SessionByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !cleaned.CleanupPending {
			break
		}
		if time.Now().After(until) {
			t.Fatal("late owned resource cleanup did not complete")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := direct.NetworkInspect(ctx, "pandbox-"+id+"-services", client.NetworkInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Fatal("late own resource remains", err)
	}
	if _, err := direct.NetworkInspect(ctx, "pandbox-"+neighbor+"-services", client.NetworkInspectOptions{}); err != nil {
		t.Fatal("neighbor resource removed", err)
	}
	if creates.Load() != 1 {
		t.Fatal("uncertain Create dispatched twice")
	}
	t.Log("provisioning-ambiguous-create: PASS; real lost response, injected observation failure, finite original deadline, exact late-resource cleanup, neighbor retained")
}

func dockerProxyUpstream(t *testing.T) (*url.URL, *http.Transport) {
	t.Helper()
	endpoint := os.Getenv("DOCKER_HOST")
	if endpoint == "" {
		endpoint = "unix:///var/run/docker.sock"
	}
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatalf("parse Docker endpoint: %v", err)
	}
	switch upstream.Scheme {
	case "tcp":
		upstream.Scheme = "http"
		return upstream, nil
	case "http", "https":
		return upstream, nil
	case "unix":
		socket := upstream.Path
		if socket == "" {
			socket = upstream.Host
		}
		if socket == "" {
			t.Fatal("Docker Unix socket path is empty")
		}
		upstream = &url.URL{Scheme: "http", Host: "docker"}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}
		return upstream, transport
	default:
		t.Fatalf("unsupported Docker endpoint scheme %q", upstream.Scheme)
		return nil, nil
	}
}

// One positive lifecycle journey shares the required API workspace and Mongo
// image. Cold profile/tool resolution remains in the addressed environment suite.
func runPreparedMongoSandbox(t *testing.T, ctx context.Context, runtime *dockerRuntime.Runtime, store *mongodb.Store, resolution environment.Resolution) {
	t.Helper()
	now := time.Now().UTC()
	id := fmt.Sprintf("mongo-ready-%d", now.UnixNano())
	record := session.Record{ID: id, OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: id, RequestFingerprint: strings.Repeat("c", 64), Status: session.StateProvisioning, SandboxImage: resolution.WorkspaceImage, Environment: &resolution, Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
	if _, out, err := store.InsertSessionIntentRecord(ctx, record, 0); err != nil || out != session.LifecycleApplied {
		t.Fatal(out, err)
	}
	controller, err := session.NewController(t.Context(), 1, store, runtime, runtime, e2eProvisioner{runtime}, e2eImages{resolution.WorkspaceImage}, session.DefaultControllerConfig(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	controller.SetObserver(provisioningPhaseLog{t: t, started: now})
	facade, err := session.NewService(store, runtime, e2eProvisioner{runtime}, e2eImages{resolution.WorkspaceImage})
	if err != nil {
		t.Fatal(err)
	}
	if err := facade.SetController(controller); err != nil {
		t.Fatal(err)
	}
	controller.Start()
	var anonymousVolumes []string
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if out, err := store.RequestSessionDeletion(cleanupCtx, id, "delete-"+id, session.DeleteOptions{Force: true}, time.Now().UTC()); err != nil || out != session.LifecycleApplied {
			t.Errorf("delete accepted: %s %v", out, err)
			return
		}
		controller.Notify(id)
		if _, done, err := controller.Wait(cleanupCtx, id, func(r session.Record) bool { return r.Status == session.StateDeleted }); err != nil || !done {
			t.Errorf("Mongo cleanup: %v %v", done, err)
		}
		direct, err := client.New(client.FromEnv)
		if err != nil {
			t.Error(err)
			return
		}
		defer direct.Close()
		for _, volume := range anonymousVolumes {
			if _, err := direct.VolumeInspect(cleanupCtx, volume, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
				t.Errorf("anonymous service volume retained: %s %v", volume, err)
			}
		}
	}()
	controller.Notify(id)
	ready, err := waitPreparedMongoReadiness(ctx, controller.Wait, id)
	if err != nil {
		t.Fatalf("Mongo sandbox not ready: elapsed=%s %v", time.Since(now), err)
	}
	if ready.ContainerID == "" || ready.Environment == nil || ready.Environment.LocalImage != resolution.LocalImage || ready.Environment.WorkspaceImage != resolution.WorkspaceImage || !reflect.DeepEqual(ready.Environment.Services, resolution.Services) {
		t.Fatal("frozen Mongo/workspace binding lost")
	}

	direct, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	service, err := direct.ContainerInspect(ctx, "pandbox-"+id+"-mongo", client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, mount := range service.Container.Mounts {
		if mount.Type == "volume" && mount.Destination == "/data/configdb" {
			anonymousVolumes = append(anonymousVolumes, mount.Name)
		}
	}
	if len(anonymousVolumes) != 1 {
		t.Fatalf("Mongo anonymous-volume negative control missing: %+v", service.Container.Mounts)
	}
	t.Log("prepared-mongo-sandbox: PASS; real lifecycle, service readiness, frozen binding and deletion")
}

// Log metadata-only phase evidence rather than dumping a session's environment.
type provisioningPhaseLog struct {
	t       *testing.T
	started time.Time
}

func (l provisioningPhaseLog) ObserveLifecycle(event session.LifecycleObservation) {
	l.t.Logf("provisioning-phase: elapsed_ms=%d action=%s step=%s duration_ms=%d outcome=%s reason=%s attempt=%d", time.Since(l.started).Milliseconds(), event.Action, event.Step, event.PhaseDurationMillis, event.Outcome, event.Reason, event.Attempt)
}
