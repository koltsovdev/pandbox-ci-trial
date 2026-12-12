//go:build e2e

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func TestComponentCatalogHTTPReadsAndCommandsAcrossManagers(t *testing.T) {
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MongoDB required")
		}
		t.Skip("MongoDB required")
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = fmt.Sprintf("/pandbox_catalog_http_%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	first, err := mongodb.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close(context.Background())
	second, err := mongodb.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(context.Background())
	authentication, err := auth.NewService(second)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := authentication.CreateServiceToken(ctx, "catalog-tests", []string{"sessions:read", "sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	_, readOnly, err := authentication.CreateServiceToken(ctx, "catalog-readonly", []string{"sessions:read"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := tools.ServiceConfig{BaseImage: "sha256:" + strings.Repeat("a", 64), Platform: tools.DefaultPlatform}
	newManager := func(store *mongodb.Store) *httptest.Server {
		service, err := tools.NewCatalogService(store, cfg)
		if err != nil {
			t.Fatal(err)
		}
		api := toolAPI{catalog: service, sessions: sessionAPI{auth: authAPI{service: authentication}}}
		mux := http.NewServeMux()
		api.register(mux)
		profiles := profileAPI{store: store, catalogConfig: cfg, sessions: api.sessions}
		profiles.register(mux)
		return httptest.NewServer(mux)
	}
	a, b := newManager(first), newManager(second)
	defer a.Close()
	defer b.Close()
	request := func(server *httptest.Server, method, path, body, credential string, expected int) tools.ComponentVersionResult {
		t.Helper()
		r, _ := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if credential != "" {
			r.Header.Set("Authorization", "Bearer "+credential)
		}
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != expected {
			t.Fatalf("%s %s=%d want %d", method, path, response.StatusCode, expected)
		}
		var result tools.ComponentVersionResult
		if expected == 200 || expected == 202 || expected == 201 {
			if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	path := "/v1/components/services/mongo/versions"
	request(a, "GET", path, "", "", 401)
	request(a, "POST", path+"/refresh", `{"action":"ensure"}`, readOnly, 401)
	for range 20 {
		for _, server := range []*httptest.Server{a, b} {
			result := request(server, "GET", path, "", token, 200)
			if result.LatestVersion != nil || result.Refresh.Generation != 0 {
				t.Fatal("GET admitted discovery")
			}
		}
	}
	requested := request(a, "POST", path+"/refresh", `{"action":"ensure"}`, token, 202)
	duplicate := request(b, "POST", path+"/refresh", `{"action":"ensure"}`, token, 202)
	if requested.Refresh.Generation != duplicate.Refresh.Generation {
		t.Fatal("two manager commands created separate generations")
	}
	var calls, firstPages atomic.Int64
	var denied atomic.Bool
	denied.Store(true)
	tag := func(version string) map[string]any {
		return map[string]any{"name": version, "digest": "sha256:" + strings.Repeat("a", 64), "images": []map[string]string{{"os": "linux", "architecture": "amd64", "digest": "sha256:" + strings.Repeat("b", 64)}}}
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest"):
			json.NewEncoder(w).Encode(tag("latest"))
		case strings.HasSuffix(r.URL.Path, "/8.0.4"):
			json.NewEncoder(w).Encode(tag("8.0.4"))
		case r.URL.Query().Get("page") == "2":
			if denied.Load() {
				http.Error(w, "permission denied", 403)
			} else {
				json.NewEncoder(w).Encode(map[string]any{"results": []any{}, "next": nil})
			}
		default:
			firstPages.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"results": []any{tag("8.0.4")}, "next": "?page=2"})
		}
	}))
	defer provider.Close()
	request(a, "POST", "/v1/environment-profiles", `{"name":"Catalog consumer","definition":{"tools":[],"services":[{"id":"mongo","selector":{"kind":"latest"},"mongo_mode":"standalone"}]}}`, token, 201)
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, fmt.Appendf(nil, `#!/bin/sh
case "$*" in
  'info --format {{json .}}') echo '{"ID":"catalog-fixture","OSType":"linux","Architecture":"amd64","NCPU":1,"CgroupVersion":"2"}' ;;
  'image inspect --format {{json .}} %s') echo '{"Id":"%s","Os":"linux","Architecture":"amd64"}' ;;
  'image inspect --format {{json .Config.Labels}} %s') echo '{"io.pandbox.tool-unit.abi":"catalog-fixture","io.pandbox.runtime.contract":"34184fd3cbdb21e4eab987bbb76cf3309f8c7e02c389e60f49c782066859f1b1"}' ;;
  *) exit 1 ;;
esac
`, cfg.BaseImage, cfg.BaseImage, cfg.BaseImage), 0o700); err != nil {
		t.Fatal(err)
	}
	startWorker := func(store *mongodb.Store) func() {
		worker, err := tools.NewWorker(store, nil, tools.BuildxBuilder{DockerBinary: docker, EngineID: "catalog-fixture"},
			tools.WorkerConfig{Service: cfg, UnitVolumes: true, PollEvery: 20 * time.Millisecond, RefreshEvery: time.Hour, Mise: catalogHTTPMise{},
				ServiceImages: tools.ServiceImageResolver{Endpoint: provider.URL, EnsureCachedImage: func(_ context.Context, image, platform string) (string, error) {
					if image != "docker.io/library/mongo@sha256:"+strings.Repeat("a", 64) || platform != cfg.Platform {
						return "", fmt.Errorf("unexpected catalog service image: %s (%s)", image, platform)
					}
					return image, nil
				}}})
		if err != nil {
			t.Fatal(err)
		}
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); _ = worker.Run(runCtx) }()
		return func() {
			stop()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("worker did not join owned tasks")
			}
		}
	}
	await := func(server *httptest.Server, phase string) tools.ComponentVersionResult {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			result := request(server, "GET", path, "", token, 200)
			if result.Refresh.Phase == phase {
				return result
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("catalog never reached %s", phase)
		return tools.ComponentVersionResult{}
	}
	stopWorker := startWorker(first)
	t.Cleanup(func() { stopWorker() })
	result := await(b, tools.CatalogFailed)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		profiles, err := second.ListEnvironmentProfiles(ctx, "owner")
		if err != nil {
			t.Fatal(err)
		}
		ready := false
		for _, p := range profiles {
			ready = ready || p.Name == "Catalog consumer" && p.UnitDesired != nil
		}
		if ready {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stopWorker()
	if result.Refresh.Failure == nil || result.Refresh.Failure.Code != "upstream_denied" || len(result.Versions) != 1 || result.LatestVersion == nil {
		t.Fatalf("partial failure=%+v", result)
	}
	baseline := calls.Load()
	for range 20 {
		for _, server := range []*httptest.Server{a, b} {
			read := request(server, "GET", path, "", token, 200)
			if read.Refresh.Phase != tools.CatalogFailed || read.Refresh.Failure.Code != "upstream_denied" {
				t.Fatal("provider failure became transport HTTP error")
			}
		}
	}
	if calls.Load() != baseline {
		t.Fatal("GET executed discovery")
	}
	profiles, err := second.ListEnvironmentProfiles(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	var resolution *environment.Resolution
	for _, profile := range profiles {
		if profile.Name == "Catalog consumer" {
			resolution = profile.UnitDesired
		}
	}
	if resolution == nil || len(resolution.Services) != 1 || resolution.Services[0].Version != "8.0.4" || resolution.Services[0].PlatformDigest != "sha256:"+strings.Repeat("b", 64) {
		t.Fatalf("profile did not freeze selected catalog identity: %+v", resolution)
	}
	denied.Store(false)
	if result.RetryAfterMS > 0 {
		time.Sleep(time.Duration(result.RetryAfterMS)*time.Millisecond + 20*time.Millisecond)
	}
	request(b, "POST", path+"/refresh", fmt.Sprintf(`{"action":"retry","expected_generation":%d}`, result.Refresh.Generation), token, 202)
	stopWorker = startWorker(second)
	restored := await(a, tools.CatalogIdle)
	stopWorker()
	if !restored.Complete || !restored.Fresh || firstPages.Load() != 1 {
		t.Fatalf("recovery restarted history or lost authority: %+v first pages %d", restored, firstPages.Load())
	}
	request(a, "GET", "/v1/components/services/unknown/versions", "", token, 404)
	request(a, "POST", path+"/refresh", `{"action":"retry"}`, token, 400)
	first.Close(ctx)
	request(a, "GET", path, "", token, 503)
	t.Log("component-catalog-http: PASS; two authenticated managers; cold/failed GET is pure; one durable generation; Mongo failure is 503; read-only command denied")
}

type catalogHTTPMise struct{}

func (catalogHTTPMise) Registry(context.Context) ([]tools.MiseRegistryEntry, error) {
	return []tools.MiseRegistryEntry{}, nil
}
func (catalogHTTPMise) Versions(context.Context, tools.MiseRegistryEntry) (tools.MiseVersionSnapshot, error) {
	return tools.MiseVersionSnapshot{}, errors.New("unrequested external mise fixture")
}
func (catalogHTTPMise) FreezeInput(context.Context, []environment.Tool, string) (tools.MiseFrozenInput, error) {
	return tools.MiseFrozenInput{Config: []byte("[tools]\n"), Lock: []byte("[tools]\n")}, nil
}
