//go:build e2e

package httpapi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
)

type deleteOverlapFixture struct {
	ctx        context.Context
	store      *mongodb.Store
	runtime    *dockerRuntime.Runtime
	sessions   *session.Service
	collector  *observability.Collector
	recorder   *observability.Recorder
	logs       *gelfFixture
	fault      *deleteOverlapProxy
	deleteDone chan error
}

func setupDeleteOverlap(t *testing.T) *deleteOverlapFixture {
	t.Helper()
	uri, image, workspaceImage := os.Getenv("MONGO_TEST_URI"), os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE"), os.Getenv("PANDBOX_TEST_WORKSPACE_IMAGE")
	if uri == "" || image == "" || workspaceImage == "" {
		t.Skip("real Docker/Mongo workspace images required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	logger, logs := deleteOverlapLogging(t)
	store, installation := deleteOverlapStore(t, deleteOverlapStoreConfig{ctx: ctx, uri: uri, image: image, workspaceImage: workspaceImage})
	deleteOverlapDirectRuntime(t, installation, logger, store)
	fault, host := newDeleteOverlapProxy(t)
	t.Setenv("DOCKER_HOST", host)
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	runtime, err := dockerRuntime.Open(installation, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	f := &deleteOverlapFixture{ctx: ctx, store: store, runtime: runtime, logs: logs, fault: fault}
	f.startServices(t, image, installation, logger)
	return f
}

func deleteOverlapLogging(t *testing.T) (*slog.Logger, *gelfFixture) {
	t.Helper()
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = receiver.Close() })
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: fmt.Sprintf("127.0.0.1:%d", receiver.LocalAddr().(*net.UDPAddr).Port), Environment: "ci", Component: "manager", DeploymentID: "delete-collector-overlap"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(exporter.Close)
	return logger, &gelfFixture{conn: receiver}
}

type deleteOverlapStoreConfig struct {
	ctx                        context.Context
	uri, image, workspaceImage string
}

func deleteOverlapStore(t *testing.T, config deleteOverlapStoreConfig) (*mongodb.Store, string) {
	t.Helper()
	parsed, err := url.Parse(config.uri)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = fmt.Sprintf("/pandbox_delete_overlap_%d", time.Now().UnixNano())
	store, err := mongodb.Open(config.ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = store.Close(cleanup)
	})
	seedReadyDefaultE2E(t, config.ctx, store, config.image, config.workspaceImage)
	installation, err := store.InstallationID(config.ctx)
	if err != nil {
		t.Fatal(err)
	}
	prepareCIAuthVolume(t, installation)
	return store, installation
}

func deleteOverlapDirectRuntime(t *testing.T, installation string, logger *slog.Logger, store *mongodb.Store) {
	t.Helper()
	// Keep a direct owned client for cleanup even if the injected ACK is lost.
	direct, err := dockerRuntime.Open(installation, logger)
	if err != nil {
		t.Fatal(err)
	}
	direct.SetDeletedFilesRepository(store)
	t.Cleanup(func() { _ = direct.Close() })
	retainedfiles.Register(t, store, installation)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		managed, err := direct.ListManaged(cleanup)
		if err != nil {
			t.Error(err)
			return
		}
		for _, sandbox := range managed {
			if err := direct.Delete(cleanup, sandbox); err != nil {
				t.Error(err)
			}
		}
	})
}

func (f *deleteOverlapFixture) startServices(t *testing.T, image, installation string, logger *slog.Logger) {
	t.Helper()
	ctx, store, runtime := f.ctx, f.store, f.runtime
	sessions, err := session.NewServiceWithLogger(store, runtime, e2eProvisioner{runtime: runtime}, e2eImages{image: image}, logger)
	if err != nil {
		t.Fatal(err)
	}
	controller, err := session.NewController(ctx, 1, store, runtime, runtime, e2eProvisioner{runtime: runtime}, e2eImages{image: image}, session.DefaultControllerConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.SetController(controller); err != nil {
		t.Fatal(err)
	}
	controller.Start()
	t.Cleanup(func() { _ = controller.Close() })
	recorder := observability.NewRecorder(logger, installation)
	collector, err := observability.NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatal(err)
	}
	collector.SetSessions(store)
	f.sessions, f.collector, f.recorder = sessions, collector, recorder
}
