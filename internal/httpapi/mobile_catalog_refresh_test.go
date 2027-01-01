package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

// catalogWorkspaceSource finishes every refresh before the first read.
type catalogWorkspaceSource struct{ mobileWorkspaceSource }

func (*catalogWorkspaceSource) ComponentCatalogStates(_ context.Context, names []workspace.CatalogName) (map[workspace.CatalogName]tools.ComponentCatalogState, error) {
	states := map[workspace.CatalogName]tools.ComponentCatalogState{}
	for _, name := range names {
		states[name] = tools.ComponentCatalogState{Revision: 3, Phase: tools.CatalogIdle}
	}
	return states, nil
}

// refreshableCatalog accepts a refresh and answers like the catalog service.
type refreshableCatalog struct{ componentCatalogFixture }

func (c *refreshableCatalog) RequestComponentVersions(_ context.Context, _, _ string, _ tools.CatalogRequest) (tools.ComponentVersionResult, error) {
	return tools.ComponentVersionResult{Revision: 2, Refresh: tools.CatalogRefresh{Phase: tools.CatalogQueued, Deadline: time.Now().Add(time.Minute)}}, c.err
}

// A device asks for fresh versions and hears in its stream when to read them.
func TestMobileComponentRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, err := workspace.NewManager(t.Context(), &catalogWorkspaceSource{}, workspace.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
		if err != nil {
			t.Fatal(err)
		}
		catalog := &refreshableCatalog{}
		f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Sessions, cfg.Tools, cfg.Workspace = sessions, catalog, manager })
		token := f.signIn()
		device, err := manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(token))
		if err != nil {
			t.Fatal(err)
		}
		defer device.Close()
		refresh := func(body string) *httptest.ResponseRecorder {
			return f.serve(withBearer(jsonRequest(http.MethodPost, "/v1/components/tools/go/versions/refresh", json.RawMessage(body)), token))
		}
		wantError(t, refresh(`{"action":"ensure","force":true}`), http.StatusBadRequest, "invalid_request")
		catalog.err = tools.ErrComponentUnsupported
		wantError(t, refresh(`{"action":"ensure"}`), http.StatusNotFound, "component_not_found")
		catalog.err = nil
		if done := refresh(`{"action":"ensure"}`); done.Code != http.StatusAccepted || !strings.Contains(done.Body.String(), `"phase":"queued"`) {
			t.Fatalf("refresh = %d %s", done.Code, done.Body.String())
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		var heard []string
		for {
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			frame, err := device.NextFrame(ctx)
			cancel()
			if err != nil {
				break
			}
			if strings.Contains(string(frame.Payload), `"kind":"component_catalog"`) {
				heard = append(heard, string(frame.Payload))
			}
		}
		if len(heard) != 2 || !strings.Contains(heard[0], `"revision":2,"phase":"queued"`) || !strings.Contains(heard[1], `"revision":3,"phase":"idle"`) {
			t.Fatalf("the device heard %q", heard)
		}
	})
}
