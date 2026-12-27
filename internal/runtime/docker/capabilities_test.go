package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	networktypes "github.com/moby/moby/api/types/network"
	systemtypes "github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/resourcegroup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestCapabilityDeniedDespiteHealthyPing(t *testing.T) {
	var creates int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		path := request.URL.Path
		if request.Method == http.MethodPost {
			creates++
		}
		switch {
		case strings.HasSuffix(path, "/_ping"):
			w.Header().Set("API-Version", "1.48")
			_, _ = io.WriteString(w, "OK")
		case strings.Contains(path, "/images/"):
			json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:fixture", "Os": "linux", "Architecture": "amd64", "Config": map[string]any{}})
		default:
			w.WriteHeader(403)
			json.NewEncoder(w).Encode(map[string]string{"message": "private forbidden HTML must never appear in public reason"})
		}
	}))
	defer server.Close()
	cli, err := client.New(client.WithHost(server.URL), client.WithAPIVersion("1.48"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	runtime := &Runtime{engine: cli, installationID: "probe-install", mutationCtx: context.Background(), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := runtime.Check(context.Background()); err != nil {
		t.Fatal("healthy Ping rejected before semantic check", err)
	}
	err = runtime.VerifyCapabilities(context.Background(), "fixture")
	if !errdefs.IsPermissionDenied(err) || creates != 0 || !errors.Is(runtime.CheckAllocation(), appRuntime.ErrRuntimeCapabilityUnavailable) {
		t.Fatalf("check=%v creates=%d ready=%v", err, creates, runtime.CheckAllocation())
	}
	if appRuntime.ProvisioningReason(err) != "permission_denied" {
		t.Fatal("provider body leaked into reason")
	}
}

type missingKillEngine struct{ *subnetProbeEngine }

func (e missingKillEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{ExitCode: resourcegroup.ProbeKillMissing}, nil
}

func TestCapabilityProbeReportsMissingKernelKill(t *testing.T) {
	engine := missingKillEngine{&subnetProbeEngine{networks: make(map[string]networktypes.Inspect)}}
	r := &Runtime{engine: engine, installationID: "probe-install"}
	err := r.VerifyCapabilities(t.Context(), "fixture")
	if !errors.Is(err, resourcegroup.ErrKillMissing) || appRuntime.ProvisioningReason(err) != "cgroup_kill_missing" ||
		!appRuntime.PermanentProvisioningError(err) || !errors.Is(r.CheckAllocation(), appRuntime.ErrRuntimeCapabilityUnavailable) {
		t.Fatalf("probe returned %v, allocation %v", err, r.CheckAllocation())
	}
}

// The capability probe keeps the HostConfig it had before the pool path
// probe began to share its sandbox profile.
func TestCapabilityProbeHostConfigIsTheSandboxProfile(t *testing.T) {
	engine := &subnetProbeEngine{info: systemtypes.Info{ServerVersion: "29.4.0"}, networks: make(map[string]networktypes.Inspect)}
	runtime := &Runtime{engine: engine, installationID: "probe-install"}
	if err := runtime.VerifyCapabilities(t.Context(), "fixture"); err != nil {
		t.Fatal(err)
	}
	name := engine.createdName
	pids, init := int64(-1), true
	want := containertypes.HostConfig{Init: &init, NetworkMode: containertypes.NetworkMode(name), ReadonlyRootfs: true, CapDrop: []string{"ALL"}, CapAdd: []string{"SETUID", "SETGID"},
		CgroupnsMode: containertypes.CgroupnsModePrivate, SecurityOpt: []string{"no-new-privileges:true", "writable-cgroups:true"}, Resources: containertypes.Resources{PidsLimit: &pids},
		Tmpfs: map[string]string{"/tmp": "rw,noexec,nosuid,size=256m"}, Mounts: []mounttypes.Mount{{Type: mounttypes.TypeVolume, Source: name, Target: "/probe"}}}
	if !strings.HasPrefix(name, "pandbox-probe-install-probe-") || !reflect.DeepEqual(engine.createdHost, want) {
		t.Fatalf("capability probe host config = %+v, want %+v", engine.createdHost, want)
	}
}

func TestCapabilityServiceSubnetUsesOwnedProofOrOrdinaryFallback(t *testing.T) {
	pools := []systemtypes.NetworkAddressPool{{Base: netip.MustParsePrefix("10.80.0.0/16"), Size: 24}}
	for _, test := range []struct {
		name, version, smallReply string
		pools                     []systemtypes.NetworkAddressPool
		infoErr, ordinaryErr      error
		wantSmallProbe, wantSmall bool
		wantProof                 ServiceSubnetProof
	}{
		{name: "size first when ordinary pool is exhausted", version: "29.4.0", ordinaryErr: errdefs.ErrInvalidArgument, wantSmallProbe: true, wantSmall: true, wantProof: ServiceSubnetConfirmed},
		{name: "unknown version", version: "unknown", wantProof: serviceSubnetUnknownVersion},
		{name: "Engine 28", version: "28.5.2", wantProof: serviceSubnetOlderEngine},
		{name: "operator pools", version: "29.4.0", pools: pools, wantProof: serviceSubnetConfiguredPools},
		{name: "unreadable info", version: "29.4.0", infoErr: errdefs.ErrUnavailable, wantProof: serviceSubnetInfoUnavailable},
		{name: "literal subnet", version: "29.4.0", smallReply: "literal", wantSmallProbe: true, wantProof: serviceSubnetUnprovedReadback},
		{name: "wrong concrete prefix", version: "29.4.0", smallReply: "wrong prefix", wantSmallProbe: true, wantProof: serviceSubnetUnprovedReadback},
		{name: "ordinary bad request", version: "29.4.0", smallReply: "bad request", wantSmallProbe: true, wantProof: serviceSubnetCreateRefused},
		{name: "exhausted", version: "29.4.0", smallReply: "exhausted", wantSmallProbe: true, wantProof: serviceSubnetCreateRefused},
		{name: "timeout with committed create", version: "29.4.0", smallReply: "lost reply", wantSmallProbe: true, wantProof: serviceSubnetCreateUnknown},
		{name: "timeout commits during ordinary create", version: "29.4.0", smallReply: "late commit", wantSmallProbe: true, wantProof: serviceSubnetCreateUnknown},
		{name: "timeout commits with a wrong prefix", version: "29.4.0", smallReply: "late wrong prefix", wantSmallProbe: true, wantProof: serviceSubnetCreateUnknown},
		{name: "explicit refusal does not authorize adoption on conflict", version: "29.4.0", smallReply: "refused", ordinaryErr: errdefs.ErrConflict, wantSmallProbe: true, wantProof: serviceSubnetUnverified},
		{name: "unproved read-back", version: "29.4.0", smallReply: "unreadable", wantSmallProbe: true, wantProof: serviceSubnetUnprovedReadback},
		{name: "both probes fail", version: "29.4.0", smallReply: "bad request", ordinaryErr: errdefs.ErrInvalidArgument, wantSmallProbe: true, wantProof: serviceSubnetUnverified},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := &subnetProbeEngine{
				info:    systemtypes.Info{ServerVersion: test.version, DefaultAddressPools: test.pools},
				infoErr: test.infoErr, ordinaryErr: test.ordinaryErr, smallReply: test.smallReply,
				networks: make(map[string]networktypes.Inspect),
			}
			runtime := &Runtime{engine: engine, installationID: "probe-install"}
			err := runtime.VerifyCapabilities(t.Context(), "fixture")
			if test.ordinaryErr != nil && !test.wantSmall {
				if !errors.Is(err, test.ordinaryErr) || runtime.CheckAllocation() == nil {
					t.Fatalf("startup = %v, allocation = %v", err, runtime.CheckAllocation())
				}
			} else if err != nil || runtime.CheckAllocation() != nil {
				t.Fatalf("startup = %v, allocation = %v", err, runtime.CheckAllocation())
			}
			if proof := runtime.ServiceSubnetProof(); proof != test.wantProof {
				t.Fatalf("verification evidence = %q, want %q", proof, test.wantProof)
			}
			var wantEvents []string
			if test.wantSmallProbe {
				wantEvents = append(wantEvents, "inspect", "small create", "inspect")
				if test.wantSmall || test.smallReply == "literal" || test.smallReply == "wrong prefix" || test.smallReply == "unreadable" {
					wantEvents = append(wantEvents, "inspect")
				}
				if test.smallReply == "literal" || test.smallReply == "wrong prefix" || test.smallReply == "unreadable" || test.smallReply == "lost reply" {
					wantEvents = append(wantEvents, "remove")
				}
			} else {
				wantEvents = []string{"inspect"}
			}
			if !test.wantSmall {
				wantEvents = append(wantEvents, "ordinary create", "inspect")
			}
			if test.smallReply == "late commit" {
				wantEvents = append(wantEvents, "inspect")
			}
			if test.smallReply == "late wrong prefix" {
				wantEvents = append(wantEvents, "inspect", "remove", "ordinary create", "inspect")
			}
			if test.wantSmall || test.ordinaryErr == nil || test.smallReply == "refused" {
				wantEvents = append(wantEvents, "remove")
			}
			if !reflect.DeepEqual(engine.events, wantEvents) || len(engine.networks) != 0 || engine.container.Name != "" || engine.volume.Name != "" {
				t.Fatalf("probe events = %v, want %v, leftover networks = %v, container = %q, volume = %q",
					engine.events, wantEvents, engine.networks, engine.container.Name, engine.volume.Name)
			}
			if test.wantSmallProbe && !test.wantSmall && !reflect.DeepEqual(engine.requests[0].Labels, engine.requests[1].Labels) {
				t.Fatal("fallback changed the owned probe identity")
			}
			if test.ordinaryErr != nil && !test.wantSmall {
				return
			}
			result, err := runtime.EnsureServiceNetwork(t.Context(), "session", "op", "spec")
			if err != nil || result.Outcome != appRuntime.OutcomeConfirmed {
				t.Fatalf("service create = %+v, %v", result, err)
			}
			request := engine.requests[len(engine.requests)-1]
			want := client.NetworkCreateOptions{Driver: "bridge", Labels: runtime.resourceIdentityLabels("session", serviceNetworkRole, "op", "spec")}
			if test.wantSmall {
				want.IPAM = &networktypes.IPAM{Config: []networktypes.IPAMConfig{{Subnet: netip.MustParsePrefix("0.0.0.0/28")}}}
			}
			if !reflect.DeepEqual(request, want) {
				t.Fatalf("create IPAM = %+v, want %+v, request = %+v", request.IPAM, want.IPAM, request)
			}
		})
	}
}

func TestOptionalSubnetTimeoutLeavesMandatoryStartupBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := &subnetProbeEngine{
			info: systemtypes.Info{ServerVersion: "29.4.0"}, smallReply: "wait for deadline",
			networks: make(map[string]networktypes.Inspect), containerDelay: 89 * time.Second,
			infoDelay: 2 * time.Second, cleanupReadDelay: 3 * time.Second,
		}
		runtime := &Runtime{engine: engine, installationID: "probe-install"}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		started := time.Now()
		if err := runtime.VerifyCapabilities(ctx, "fixture"); err != nil {
			t.Fatalf("mandatory verification lost its original budget: %v", err)
		}
		if elapsed := time.Since(started); elapsed != 102*time.Second ||
			runtime.CheckAllocation() != nil || runtime.ServiceSubnetProof() != serviceSubnetCreateUnknown {
			t.Fatalf("elapsed = %s, allocation = %v, proof = %q", elapsed, runtime.CheckAllocation(), runtime.ServiceSubnetProof())
		}
	})
}

func TestLateSubnetRecoveryLeavesMandatoryStartupBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := &subnetProbeEngine{
			info: systemtypes.Info{ServerVersion: "29.4.0"}, smallReply: "late commit",
			networks: make(map[string]networktypes.Inspect), containerDelay: 89 * time.Second,
			conflictReadDelay: 3 * time.Second,
		}
		runtime := &Runtime{engine: engine, installationID: "probe-install"}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		started := time.Now()
		if err := runtime.VerifyCapabilities(ctx, "fixture"); err != nil {
			t.Fatalf("late subnet recovery spent the mandatory budget: %v", err)
		}
		if elapsed := time.Since(started); elapsed != 92*time.Second || len(engine.networks) != 0 ||
			runtime.CheckAllocation() != nil || runtime.ServiceSubnetProof() != serviceSubnetCreateUnknown {
			t.Fatalf("elapsed = %s, networks = %d, allocation = %v, proof = %q", elapsed,
				len(engine.networks), runtime.CheckAllocation(), runtime.ServiceSubnetProof())
		}
	})
}

func TestCapabilityProbeNeverUsesOrRemovesAForeignNetwork(t *testing.T) {
	for _, reply := range []string{"foreign subnet", "foreign late commit"} {
		t.Run(reply, func(t *testing.T) {
			engine := &subnetProbeEngine{
				info: systemtypes.Info{ServerVersion: "29.4.0"}, smallReply: reply,
				networks: make(map[string]networktypes.Inspect),
			}
			runtime := &Runtime{engine: engine, installationID: "probe-install"}
			err := runtime.VerifyCapabilities(t.Context(), "fixture")
			network := engine.networks[engine.probeName]
			if !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || runtime.CheckAllocation() == nil ||
				engine.containerCreates != 0 || network.Labels[installationLabel] != "foreign-install" {
				t.Fatalf("startup = %v, container creates = %d, remaining network = %+v", err, engine.containerCreates, network.Network)
			}
		})
	}
}

func TestServiceSubnetStartupEvidenceProductionHandler(t *testing.T) {
	for _, test := range []struct {
		name, version, wantProof string
		containerCreateErr       error
		networkRemoveErr         error
	}{
		{name: "confirmed", version: "29.4.0", wantProof: "confirmed"},
		{name: "fallback", version: "28.5.2", wantProof: "engine_before_29"},
		{name: "mandatory check failed", version: "29.4.0", containerCreateErr: errdefs.ErrUnavailable},
		{name: "cleanup failed", version: "29.4.0", networkRemoveErr: errdefs.ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Component: "manager"}, &output)
			if err != nil {
				t.Fatal(err)
			}
			defer exporter.Close()
			engine := &subnetProbeEngine{
				info:               systemtypes.Info{ServerVersion: test.version},
				networks:           make(map[string]networktypes.Inspect),
				containerCreateErr: test.containerCreateErr,
				networkRemoveErr:   test.networkRemoveErr,
			}
			runtime := &Runtime{engine: engine, installationID: "probe-install", logger: logger}
			wantErr := test.containerCreateErr
			if wantErr == nil {
				wantErr = test.networkRemoveErr
			}
			if err := runtime.VerifyCapabilities(t.Context(), "fixture"); !errors.Is(err, wantErr) {
				t.Fatalf("verification error = %v, want %v", err, wantErr)
			}
			var events []map[string]any
			for _, record := range jsonLines(t, output.Bytes()) {
				if record["event"] == "docker_service_subnet_capability_verified" {
					events = append(events, record)
				}
			}
			if wantErr != nil {
				if len(events) != 0 {
					t.Fatalf("unexpected success events after failed verification: %v", events)
				}
				return
			}
			if len(events) != 1 {
				t.Fatalf("startup success events = %v, want one", events)
			}
			if event := events[0]; event["proof"] != test.wantProof || event["installation_id"] != "probe-install" {
				t.Fatalf("startup proof = %v, installation = %v, want %q for probe-install", event["proof"], event["installation_id"], test.wantProof)
			}
		})
	}
}

type subnetProbeEngine struct {
	failureEngine
	info                 systemtypes.Info
	infoErr, ordinaryErr error
	infoDelay            time.Duration
	smallReply           string
	networks             map[string]networktypes.Inspect
	events               []string
	requests             []client.NetworkCreateOptions
	probeName            string
	readBackErr          bool
	lateNetwork          *networktypes.Inspect
	cleanupReadDelay     time.Duration
	conflictReadDelay    time.Duration
	container            client.ContainerCreateOptions
	createdName          string
	createdHost          containertypes.HostConfig
	containerDelay       time.Duration
	containerCreates     int
	containerCreateErr   error
	networkRemoveErr     error
	volume               client.VolumeCreateOptions
}

func (e *subnetProbeEngine) Info(ctx context.Context, _ client.InfoOptions) (client.SystemInfoResult, error) {
	if e.infoDelay > 0 {
		select {
		case <-time.After(e.infoDelay):
		case <-ctx.Done():
			return client.SystemInfoResult{}, ctx.Err()
		}
	}
	return client.SystemInfoResult{Info: e.info}, e.infoErr
}

func (e *subnetProbeEngine) NetworkCreate(ctx context.Context, name string, options client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	e.requests = append(e.requests, options)
	isProbe := options.Labels[roleLabel] == capabilityRole
	if isProbe && name != e.probeName {
		return client.NetworkCreateResult{}, fmt.Errorf("unexpected probe name %q", name)
	}
	if _, exists := e.networks[name]; exists {
		return client.NetworkCreateResult{}, errdefs.ErrConflict
	}
	prefix := netip.MustParsePrefix("172.30.0.0/16")
	if options.IPAM != nil {
		e.events = append(e.events, "small create")
		if got := options.IPAM.Config; len(got) != 1 || got[0].Subnet.String() != "0.0.0.0/28" {
			return client.NetworkCreateResult{}, errors.New("wrong size-only request")
		}
		if isProbe {
			if _, ok := ctx.Deadline(); !ok {
				return client.NetworkCreateResult{}, errors.New("size-only probe has no deadline")
			}
			switch e.smallReply {
			case "bad request":
				if observation, ok := ctx.Value(dockerObservationKey{}).(*dockerObservation); ok {
					observation.status = http.StatusBadRequest
				}
				return client.NetworkCreateResult{}, errdefs.ErrInvalidArgument
			case "exhausted":
				if observation, ok := ctx.Value(dockerObservationKey{}).(*dockerObservation); ok {
					observation.status = http.StatusBadRequest
				}
				return client.NetworkCreateResult{}, fmt.Errorf("all predefined address pools have been fully subnetted: %w", errdefs.ErrInvalidArgument)
			case "unreadable":
				e.readBackErr = true
			case "wait for deadline":
				<-ctx.Done()
				return client.NetworkCreateResult{}, ctx.Err()
			}
		}
		prefix = netip.MustParsePrefix("192.168.64.32/28")
		if isProbe {
			switch e.smallReply {
			case "literal":
				prefix = netip.MustParsePrefix("0.0.0.0/28")
			case "wrong prefix", "late wrong prefix":
				prefix = netip.MustParsePrefix("192.168.64.0/20")
			}
		}
	} else {
		e.events = append(e.events, "ordinary create")
		if isProbe && e.lateNetwork != nil {
			e.networks[name] = *e.lateNetwork
			e.lateNetwork = nil
			return client.NetworkCreateResult{}, errdefs.ErrConflict
		}
		if isProbe && e.ordinaryErr != nil {
			return client.NetworkCreateResult{}, e.ordinaryErr
		}
	}
	network := networktypes.Inspect{Network: networktypes.Network{
		Name: name, ID: name, Driver: options.Driver, Labels: options.Labels,
		IPAM: networktypes.IPAM{Config: []networktypes.IPAMConfig{{Subnet: prefix}}},
	}}
	if isProbe && (e.smallReply == "foreign subnet" || e.smallReply == "foreign late commit") {
		network.Labels = maps.Clone(network.Labels)
		network.Labels[installationLabel] = "foreign-install"
	}
	if isProbe && (e.smallReply == "late commit" || e.smallReply == "late wrong prefix" || e.smallReply == "foreign late commit") && options.IPAM != nil {
		e.lateNetwork = &network
		return client.NetworkCreateResult{}, context.DeadlineExceeded
	}
	if isProbe && e.smallReply == "refused" && options.IPAM != nil {
		observation, _ := ctx.Value(dockerObservationKey{}).(*dockerObservation)
		if observation != nil {
			observation.status = http.StatusBadRequest
		}
		e.lateNetwork = &network
		return client.NetworkCreateResult{}, errdefs.ErrInvalidArgument
	}
	e.networks[name] = network
	if isProbe && e.smallReply == "lost reply" && options.IPAM != nil {
		return client.NetworkCreateResult{}, context.DeadlineExceeded
	}
	return client.NetworkCreateResult{ID: name}, nil
}

func (e *subnetProbeEngine) NetworkInspect(ctx context.Context, name string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	if err := ctx.Err(); err != nil {
		return client.NetworkInspectResult{}, err
	}
	if e.probeName == "" {
		e.probeName = name
	}
	e.events = append(e.events, "inspect")
	delay := time.Duration(0)
	switch len(e.events) {
	case 3:
		delay = e.cleanupReadDelay
	case 5:
		delay = e.conflictReadDelay
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return client.NetworkInspectResult{}, ctx.Err()
		}
	}
	if e.readBackErr {
		e.readBackErr = false
		return client.NetworkInspectResult{}, errdefs.ErrUnavailable
	}
	network, ok := e.networks[name]
	if !ok {
		return client.NetworkInspectResult{}, errdefs.ErrNotFound
	}
	return client.NetworkInspectResult{Network: network}, nil
}

func (e *subnetProbeEngine) NetworkRemove(_ context.Context, name string, _ client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	e.events = append(e.events, "remove")
	if e.networkRemoveErr != nil {
		return client.NetworkRemoveResult{}, e.networkRemoveErr
	}
	delete(e.networks, name)
	return client.NetworkRemoveResult{}, nil
}

func (e *subnetProbeEngine) VolumeCreate(_ context.Context, options client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	e.volume = options
	return client.VolumeCreateResult{}, nil
}

func (e *subnetProbeEngine) VolumeInspect(_ context.Context, name string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	if name != e.volume.Name {
		return client.VolumeInspectResult{}, errdefs.ErrNotFound
	}
	var result client.VolumeInspectResult
	result.Volume.Labels = e.volume.Labels
	return result, nil
}

func (e *subnetProbeEngine) VolumeRemove(context.Context, string, client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	e.volume = client.VolumeCreateOptions{}
	return client.VolumeRemoveResult{}, nil
}

func (e *subnetProbeEngine) ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.containerCreates++
	if e.containerCreateErr != nil {
		return client.ContainerCreateResult{}, e.containerCreateErr
	}
	if e.containerDelay > 0 {
		select {
		case <-time.After(e.containerDelay):
		case <-ctx.Done():
			return client.ContainerCreateResult{}, ctx.Err()
		}
	}
	if _, exists := e.networks[string(options.HostConfig.NetworkMode)]; !exists {
		return client.ContainerCreateResult{}, errors.New("probe container has no network")
	}
	e.container = options
	e.createdName, e.createdHost = options.Name, *options.HostConfig
	return client.ContainerCreateResult{ID: options.Name}, nil
}

func (e *subnetProbeEngine) ContainerInspect(_ context.Context, name string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if name != e.container.Name {
		return client.ContainerInspectResult{}, errdefs.ErrNotFound
	}
	return client.ContainerInspectResult{Container: containertypes.InspectResponse{
		ID: name, State: &containertypes.State{}, HostConfig: e.container.HostConfig, Config: e.container.Config,
	}}, nil
}

func (e *subnetProbeEngine) ContainerRemove(context.Context, string, client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	e.container = client.ContainerCreateOptions{}
	return client.ContainerRemoveResult{}, nil
}

func (e *subnetProbeEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	conn, peer := net.Pipe()
	_ = peer.Close()
	return client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: conn, Reader: bufio.NewReader(conn)}}, nil
}
