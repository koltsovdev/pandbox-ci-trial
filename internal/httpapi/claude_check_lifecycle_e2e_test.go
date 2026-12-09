//go:build e2e

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/integrations"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/moby/moby/client"
)

// Timing policy of the check scenario. Every wait polls on checkPollInterval
// within its own budget; guest commands have their own bounds.
const (
	checkPollInterval      = 50 * time.Millisecond
	checkPublicationBudget = 15 * time.Second
	checkProvisionBudget   = 50 * time.Second
	// checkOutcomeBudget bounds the published result and the workspace cleanup
	// together.
	checkOutcomeBudget      = 45 * time.Second
	checkGuestReadTimeout   = 5 * time.Second
	checkProviderProbeLimit = 2 * time.Second
)

// checkProviderPort is where the substitute Anthropic server listens inside
// each check workspace.
const checkProviderPort = "18085"

// pollCheck evaluates ready immediately and then on checkPollInterval until it
// reports done or an error, or ctx ends.
func pollCheck(ctx context.Context, ready func() (bool, error)) error {
	ticker := time.NewTicker(checkPollInterval)
	defer ticker.Stop()
	for {
		if done, err := ready(); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// checkLifecycleFixture is the check's workspace owner. Only Anthropic is
// substituted: session admission, provisioning, managed execution, credential
// publication and deletion use the real lifecycle owner, and each new check
// workspace gets the substitute provider installed before it is handed over.
type checkLifecycleFixture struct {
	*session.Service
	runtime *dockerRuntime.Runtime
	docker  *client.Client
	created chan session.Record
}

func (f *checkLifecycleFixture) Create(ctx context.Context, request session.CreateRequest) (session.Record, error) {
	record, err := f.createReady(ctx, request)
	if err != nil {
		return record, err
	}
	if err = f.installProvider(ctx, record); err != nil {
		return record, err
	}
	f.created <- record
	return record, nil
}

// createReady admits the check workspace through the real lifecycle owner and
// waits until it is an empty headless workspace ready for work.
func (f *checkLifecycleFixture) createReady(ctx context.Context, request session.CreateRequest) (session.Record, error) {
	record, err := f.Service.Create(ctx, request)
	if err != nil {
		return record, err
	}
	err = pollCheck(ctx, func() (bool, error) {
		if record.Status == session.StateFailed {
			return false, errors.New("check workspace failed")
		}
		if record.IsReadyForWork() {
			return true, nil
		}
		var getErr error
		record, getErr = f.Service.Get(ctx, request.OwnerID, record.ID)
		return false, getErr
	})
	if err == nil && (!record.IsHeadless() || record.AgentSelection != nil || record.InitialTerminal != nil) {
		err = errors.New("check must create an empty headless workspace")
	}
	return record, err
}

// installProvider redirects only this new guest's provider traffic to a
// controlled HTTP server and waits until that server answers.
func (f *checkLifecycleFixture) installProvider(ctx context.Context, record session.Record) error {
	if err := f.redirectProvider(ctx, record); err != nil {
		return err
	}
	if err := f.startProvider(ctx, record); err != nil {
		return err
	}
	probe := appRuntime.RunRequest{Argv: []string{"node", "-e", `fetch('http://127.0.0.1:` + checkProviderPort + `/ready').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))`}, WorkingDir: "/tmp", Timeout: checkProviderProbeLimit}
	return pollCheck(ctx, func() (bool, error) {
		result, err := appRuntime.RunManaged(ctx, f.runtime, record.RuntimeIdentity(), probe)
		return err == nil && result.ExitCode == 0, nil
	})
}
func (f *checkLifecycleFixture) redirectProvider(ctx context.Context, record session.Record) error {
	read := appRuntime.RunRequest{Argv: []string{"node", "-e", `process.stdout.write(require('fs').readFileSync('/home/sandbox/.claude/settings.json','utf8'))`}, WorkingDir: "/tmp", Timeout: checkGuestReadTimeout}
	result, err := appRuntime.RunManaged(ctx, f.runtime, record.RuntimeIdentity(), read)
	if err != nil || result.ExitCode != 0 {
		return fmt.Errorf("read check settings: %v", err)
	}
	var settings map[string]any
	if err = json.Unmarshal(result.Stdout, &settings); err != nil {
		return err
	}
	settings["env"] = map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:" + checkProviderPort, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"}
	encoded, _ := json.Marshal(settings)
	return f.runtime.PutFile(ctx, record.RuntimeIdentity(), "/home/sandbox/.claude/settings.json", encoded, 0600)
}
func (f *checkLifecycleFixture) startProvider(ctx context.Context, record session.Record) error {
	source := `import http from 'node:http';import {writeClaudeFixtureMessage} from '/opt/pandbox/runtime/claude-provider-fixture.mjs';http.createServer(async(req,res)=>{if(!req.url.includes('/messages')){res.end('{}');return;}let raw='';for await(const part of req)raw+=part;const input=JSON.parse(raw);writeClaudeFixtureMessage(res,input,{type:'text',text:'OK'});}).listen(` + checkProviderPort + `,'127.0.0.1');`
	created, err := f.docker.ExecCreate(ctx, record.ContainerID, client.ExecCreateOptions{User: "sandbox", Cmd: []string{"node", "--input-type=module", "-e", source}})
	if err != nil {
		return err
	}
	_, err = f.docker.ExecStart(ctx, created.ID, client.ExecStartOptions{Detach: true})
	return err
}

// checkConnectionScenario drives the Claude connection check through the
// public API: save, publication, check, verified outcome and cleanup.
type checkConnectionScenario struct {
	origin, ownerToken string
	integrations       *integrations.Service
	workspaces         *checkLifecycleFixture
}

// configure routes the integration's Claude checks through the fixture.
func (c checkConnectionScenario) configure(store *mongodb.Store, image string) {
	c.integrations.ConfigureClaude(image, store)
	c.integrations.ConfigureClaudeChecks(c.workspaces, store)
}
func (c checkConnectionScenario) run(t *testing.T, ctx context.Context) {
	c.saveConnection(t, ctx)
	c.awaitPublication(t, ctx)
	ownerAPIRequest(t, c.origin, c.ownerToken, http.MethodPost, "/api/v1/integrations/claude/check", http.StatusAccepted).Body.Close()
	var created session.Record
	select {
	case created = <-c.workspaces.created:
	case <-time.After(checkProvisionBudget):
		t.Fatal("check did not provision its workspace through the lifecycle controller")
	}
	outcomeCtx, cancel := context.WithTimeout(ctx, checkOutcomeBudget)
	defer cancel()
	c.awaitVerified(t, outcomeCtx)
	c.awaitCleanup(t, outcomeCtx, created.ID)
}
func (c checkConnectionScenario) saveConnection(t *testing.T, ctx context.Context) {
	body := bytes.NewBufferString(`{"token":"pandbox-consumer-fixture"}`)
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, c.origin+"/api/v1/integrations/claude", body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: c.ownerToken})
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("save connection: %d %s", response.StatusCode, raw)
	}
}
func (c checkConnectionScenario) awaitPublication(t *testing.T, ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, checkPublicationBudget)
	defer cancel()
	var status integrations.Status
	var err error
	if pollCheck(ctx, func() (bool, error) {
		status, err = c.integrations.Status(ctx, "owner")
		return err == nil && status.Claude.Published, nil
	}) != nil {
		t.Fatalf("credential publication: %+v %v", status, err)
	}
}

// awaitVerified waits for the published check result through the public API.
func (c checkConnectionScenario) awaitVerified(t *testing.T, ctx context.Context) {
	var status integrations.ClaudeConnectionStatus
	if pollCheck(ctx, func() (bool, error) {
		response := ownerAPIRequest(t, c.origin, c.ownerToken, http.MethodGet, "/api/v1/integrations", http.StatusOK)
		var envelope struct {
			Integrations integrations.Status `json:"integrations"`
		}
		decodeResponse(t, response, &envelope)
		status = envelope.Integrations.Claude
		return status.CheckedAt != nil && !status.CheckRunning, nil
	}) != nil {
		t.Fatal("check did not publish its provider result")
	}
	if status.State != "verified" || !status.CanLaunch {
		t.Fatalf("check outcome=%+v", status)
	}
}
func (c checkConnectionScenario) awaitCleanup(t *testing.T, ctx context.Context, sessionID string) {
	if pollCheck(ctx, func() (bool, error) {
		deleted, err := c.workspaces.Get(ctx, "owner", sessionID)
		return errors.Is(err, session.ErrNotFound) || deleted.Status == session.StateDeleted, nil
	}) != nil {
		t.Fatal("check workspace cleanup was not completed by the lifecycle controller")
	}
}
