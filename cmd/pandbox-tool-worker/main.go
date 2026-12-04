package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/buildinfo"
	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/environmentprobe"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"github.com/koltsovdev/pandbox/internal/storage"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func main() { os.Exit(mainExit()) }
func mainExit() int {
	if (len(os.Args) == 3 && os.Args[1] == "version" && os.Args[2] == "--output=json") || (len(os.Args) == 4 && os.Args[1] == "version" && os.Args[2] == "--output" && os.Args[3] == "json") {
		if err := json.NewEncoder(os.Stdout).Encode(buildinfo.Current()); err != nil {
			return 1
		}
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(os.Args) == 3 && os.Args[1] == "environment-probe" && os.Args[2] == "check" {
		if err := environmentprobe.Check(ctx, environmentprobe.SocketPath(os.Getenv)); err != nil {
			slog.Error("environment confirmation is unavailable", "error", err)
			return 1
		}
		return 0
	}
	if len(os.Args) == 3 && os.Args[1] == "local-artifact" {
		probe, cancel := context.WithTimeout(ctx, 40*time.Second)
		defer cancel()
		labels, err := config.LoadResourceLabels(os.Getenv)
		owner := strings.TrimSpace(os.Getenv("PANDBOX_DEPLOYMENT_OWNER"))
		builder := newBuildxBuilder(owner, labels)
		local := artifact.LocalImage{EngineID: os.Getenv("PANDBOX_LOCAL_ENGINE_ID"), ImageID: os.Getenv("PANDBOX_LOCAL_IMAGE"), Platform: firstPlatform()}
		if err == nil && owner == "" {
			err = errors.New("local artifact verification requires PANDBOX_DEPLOYMENT_OWNER")
		}
		if err == nil {
			switch os.Args[2] {
			case "verify":
				if err = builder.InitializeManagedBuilder(probe); err == nil {
					local, err = builder.LocalCanary(probe)
				}
			case "inspect":
				err = builder.InspectLocalImage(probe, local)
			case "cleanup":
				err = builder.CleanupLocalCanary(probe, local)
			default:
				err = errors.New("unknown local artifact command")
			}
		}
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(map[string]any{"status": "ready", "image": local.ImageID, "local_image": local})
		}
		if err != nil {
			slog.Error("local artifact verification failed", "error", err)
			return 1
		}
		return 0
	}
	cfg := observability.LoggingConfigFromEnv(os.Getenv, "tool_worker")
	logger, exporter, err := observability.NewLogging(cfg, os.Stdout)
	if err != nil {
		slog.Error("invalid logging configuration")
		return 1
	}
	defer exporter.Close()
	slog.SetDefault(logger)
	observability.DiagnosticsReady(logger, cfg)
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("tool worker stopped", "event", "process_stopped", "outcome", "failed", "stage", "worker_run", "reason_code", "worker_run_failed", "error", err)
		return 1
	}
	return 0
}

func run(ctx context.Context) error {
	preparetrace.DumpOnSignal(ctx, "/run/pandbox-worker/default-trace.json")
	heartbeatPath := strings.TrimSpace(os.Getenv("PANDBOX_TOOL_WORKER_HEARTBEAT_FILE"))
	markReady, stopHeartbeat := startWorkerHeartbeat(ctx, heartbeatPath)
	defer stopHeartbeat()

	uri, timeout, err := config.LoadMongo(os.Getenv)
	if err != nil {
		return err
	}
	connectCtx, cancel := context.WithTimeout(ctx, timeout)
	store, err := mongodb.Connect(connectCtx, uri)
	cancel()
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		_ = store.Close(closeCtx)
	}()
	platform := strings.TrimSpace(os.Getenv("PANDBOX_TOOL_PLATFORM"))
	if platform == "" {
		platform = "linux/" + runtime.GOARCH
	}
	if platform != "linux/amd64" && platform != "linux/arm64" {
		return errors.New("PANDBOX_TOOL_PLATFORM must be linux/amd64 or linux/arm64")
	}
	base := strings.TrimSpace(os.Getenv("PANDBOX_SANDBOX_BASE_IMAGE"))
	if base == "" {
		base = "pandbox-sandbox-base:dev"
	}
	base, err = tools.ResolveLocalImage(ctx, "docker", base)
	if err != nil {
		return err
	}
	installationID, err := store.InstallationID(ctx)
	if err != nil {
		return err
	}
	slog.SetDefault(slog.Default().With("installation_id", installationID))
	observability.DiagnosticsReady(slog.Default(), observability.LoggingConfigFromEnv(os.Getenv, "tool_worker"), "installation_id", installationID)
	codexURL := strings.TrimSpace(os.Getenv("PANDBOX_CODEX_CATALOG_URL"))
	if codexURL == "" {
		codexURL = "https://registry.npmjs.org/@openai%2Fcodex"
	}
	glabURL := strings.TrimSpace(os.Getenv("PANDBOX_GITLAB_CLI_CATALOG_URL"))
	if glabURL == "" {
		glabURL = "https://gitlab.com/api/v4/projects/gitlab-org%2Fcli/releases?per_page=100"
	}
	if err := tools.ValidateEndpoint(codexURL); err != nil {
		return err
	}
	if err := tools.ValidateEndpoint(glabURL); err != nil {
		return err
	}
	resourceLabels, err := config.LoadResourceLabels(os.Getenv)
	if err != nil {
		return err
	}
	serviceConfig := tools.ServiceConfig{CatalogSources: tools.CatalogSourcesForEndpoints(codexURL, glabURL), BaseImage: base, Platform: platform, RecipeRevision: tools.CurrentRecipeRevision, MaxQueued: config.ToolArtifactQueue}
	operationalIdentity := strings.Join([]string{os.Getenv("DOCKER_HOST"), os.Getenv("BUILDX_CONFIG"), os.Getenv("XDG_CACHE_HOME"), os.Getenv("TMPDIR")}, "\x00")
	mise := tools.MiseAdapter{Command: tools.LocalMiseCommand{Binary: "/usr/local/bin/mise", CacheRoot: "/opt/pandbox/mise-cache"}}
	builder := newBuildxBuilder(installationID, resourceLabels)
	builderCtx, cancelBuilder := context.WithTimeout(ctx, 75*time.Second)
	err = builder.InitializeManagedBuilder(builderCtx)
	cancelBuilder()
	if err != nil {
		return err
	}
	engine, err := storage.NewDockerEngine()
	if err != nil {
		return err
	}
	collector := storage.Collector{Engine: engine, Builder: builder, Database: store, Inventory: store, InstallationID: installationID}
	statistics := storage.StatisticsProbes{Engine: engine, InstallationID: installationID}
	probeSocket := environmentprobe.SocketPath(os.Getenv)
	worker, err := tools.NewWorker(store, []tools.ReleaseProvider{tools.NewCodexProvider(codexURL), tools.NewGitLabCLIProviderForPlatform(glabURL, platform)}, builder, tools.WorkerConfig{Storage: collector, StorageStabilization: tools.StorageStabilization, Statistics: statistics, Service: serviceConfig, OperationalIdentity: operationalIdentity, EnvironmentProbe: environmentprobe.Client(probeSocket), Mise: mise, ServiceImages: tools.ServiceImageResolver{DockerBinary: "docker"}, Browser: tools.PlaywrightBrowserAdapter{}, MaxQueued: config.ToolArtifactQueue})
	if err != nil {
		return err
	}
	markReady()
	if heartbeatPath != "" {
		holdPath := filepath.Join(filepath.Dir(heartbeatPath), "deploy-hold")
		if _, err := os.Lstat(holdPath); err == nil {
			slog.InfoContext(ctx, "Tool preparation is waiting for deployment to commit", "event", "tool_worker_deploy_hold")
		}
		if err := waitForDeployHold(ctx, holdPath); err != nil {
			return err
		}
	}
	return worker.Run(ctx)
}

func waitForDeployHold(ctx context.Context, path string) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func newBuildxBuilder(owner string, resourceLabels map[string]string) tools.BuildxBuilder {
	return tools.BuildxBuilder{EngineID: os.Getenv("PANDBOX_ENGINE_ID"), ManagedBuilder: true, BuilderOwner: strings.TrimSpace(os.Getenv("PANDBOX_DEPLOYMENT_OWNER")), OwnerScope: owner, ImageLabels: resourceLabels}
}

func startWorkerHeartbeat(ctx context.Context, path string) (markReady, stop func()) {
	if path == "" {
		return func() {}, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	ready := make(chan struct{})
	done := make(chan struct{})
	writeWorkerHeartbeat(path, "initializing ")
	go func() {
		defer close(done)
		refreshWorkerHeartbeat(ctx, path, ready)
	}()
	return func() { close(ready) }, func() { cancel(); <-done }
}

func writeWorkerHeartbeat(path, phase string) {
	temporary := path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return
	}
	stamp := phase + strconv.FormatInt(time.Now().Unix(), 10) + "\n"
	if err := os.WriteFile(temporary, []byte(stamp), 0o640); err == nil {
		_ = os.Rename(temporary, path)
	}
}

func refreshWorkerHeartbeat(ctx context.Context, path string, ready <-chan struct{}) {
	phase := "initializing "
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ready:
			phase, ready = "", nil
			writeWorkerHeartbeat(path, phase)
		case <-ticker.C:
			writeWorkerHeartbeat(path, phase)
		}
	}
}

func firstPlatform() string {
	if value := os.Getenv("PANDBOX_TOOL_PLATFORM"); value != "" {
		return value
	}
	return "linux/" + runtime.GOARCH
}
