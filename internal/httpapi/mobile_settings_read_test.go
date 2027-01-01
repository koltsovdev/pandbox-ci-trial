package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
	"github.com/koltsovdev/pandbox/internal/integrations"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

// credentialRecords is a credential store in memory.
type credentialRecords struct {
	credentials.Repository
	mu      sync.Mutex
	records map[string]credentials.Record
	readErr error
	onRead  func() // runs once, outside the lock, before a read
	writes  int
}

func (r *credentialRecords) write(change func() bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes++
	return change(), nil
}

func (r *credentialRecords) UpsertCredential(_ context.Context, record credentials.Record) error {
	_, err := r.write(func() bool { r.records[record.ID] = record; return true })
	return err
}

func (r *credentialRecords) InsertCredential(_ context.Context, record credentials.Record) (bool, error) {
	return r.write(func() bool {
		_, exists := r.records[record.ID]
		if !exists {
			r.records[record.ID] = record
		}
		return !exists
	})
}

func (r *credentialRecords) ReplaceCredentialVersion(_ context.Context, record credentials.Record, previous []byte) (bool, error) {
	return r.write(func() bool {
		current := bytes.Equal(r.records[record.ID].Ciphertext, previous)
		if current {
			r.records[record.ID] = record
		}
		return current
	})
}

func (r *credentialRecords) DeleteCredential(_ context.Context, _, id string) error {
	_, err := r.write(func() bool { delete(r.records, id); return true })
	return err
}

func (r *credentialRecords) CredentialByID(_ context.Context, id string) (credentials.Record, error) {
	r.mu.Lock()
	if hook := r.onRead; hook != nil {
		r.onRead = nil
		r.mu.Unlock()
		hook()
		r.mu.Lock()
	}
	defer r.mu.Unlock()
	record, ok := r.records[id]
	switch {
	case r.readErr != nil:
		return credentials.Record{}, r.readErr
	case !ok:
		return credentials.Record{}, credentials.ErrNotFound
	}
	return record, nil
}

func (r *credentialRecords) ListCredentials(_ context.Context, owner string) ([]credentials.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []credentials.Record
	for _, record := range r.records {
		if record.OwnerID == owner {
			result = append(result, record)
		}
	}
	return result, r.readErr
}

type unusedAgentRuntime struct {
	appRuntime.SandboxRuntime
	appRuntime.AgentRuntime
	appRuntime.RoleProvisioningRuntime
	appRuntime.RoleProvisioningSpecFreezer
}

type unusedCodexCatalog struct{}

func (unusedCodexCatalog) ReadyMountedCodex(context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	return artifact.LocalImage{}, nil, errors.New("not used")
}

type anyGitLabToken struct{}

func (anyGitLabToken) ValidateToken(context.Context, string) error { return nil }

func TestMobileIntegrations(t *testing.T) {
	store := &credentialRecords{records: map[string]credentials.Record{}}
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		service, err := integrations.NewServiceWithCatalog(t.Context(), t.Context(), vault, anyGitLabToken{}, cfg.Auth, unusedAgentRuntime{}, unusedCodexCatalog{},
			slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Integrations = service
	})
	token := f.signIn()
	const path = "/api/v1/integrations"
	device := func() *httptest.ResponseRecorder {
		return f.serve(withBearer(httptest.NewRequest(http.MethodGet, path, nil), token))
	}
	put := func(kind, name, value string) {
		t.Helper()
		if _, err := vault.Put(t.Context(), auth.OwnerID, kind, name, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	put("gitlab", "default", mobileSecret)
	put("claude", "default", `{"revision":3,"token_revision":3,"published_revision":3,"token":"`+mobileSecret+`","health":{"state":"verified","reason":"provider_accepted","diagnostic":"`+mobileSecret+`"},"check":{"id":"`+mobileSecret+`","revision":3,"phase":"cleanup"}}`)
	put("codex", "connection", `{"schema_version":1,"revision":1,"phase":"verifying","generation":"`+mobileSecret+`","session_id":"`+mobileSecret+`"}`)

	result := device()
	if result.Code != http.StatusOK || result.Header().Get("Cache-Control") != "no-store" || strings.Contains(result.Body.String(), mobileSecret) {
		t.Fatalf("device = %d %v %s", result.Code, result.Header(), result.Body.String())
	}
	views := decodeBody(t, result)["integrations"].(map[string]any)
	claude, codex := views["claude"].(map[string]any), views["codex"].(map[string]any)
	wantKeys := func(name string, view map[string]any, keys ...string) {
		t.Helper()
		slices.Sort(keys)
		if got := slices.Sorted(maps.Keys(view)); !slices.Equal(got, keys) {
			t.Fatalf("%s = %q, want %q", name, got, keys)
		}
	}
	wantKeys("integrations", views, "gitlab", "github", "openai", "claude", "codex")
	wantKeys("claude", claude, "state", "reason_code", "can_launch", "check_running", "check_stage", "published", "context")
	wantKeys("codex", codex, "state", "reason_code", "can_launch", "check_running", "sign_in_running")
	if views["gitlab"].(map[string]any)["connected"] != true || views["openai"].(map[string]any)["connected"] != false ||
		claude["check_running"] != true || claude["check_stage"] != "cleanup" || codex["sign_in_running"] != true {
		t.Fatalf("device = %s", result.Body.String())
	}

	browser := f.serve(withBrowser(httptest.NewRequest(http.MethodGet, path, nil), f.browser, false))
	for _, field := range []string{`"claude_connection":{`, `"codex_connection":{`, `"gitlab":true`, `"check_running":false`} {
		if !strings.Contains(browser.Body.String(), field) {
			t.Fatalf("the browser's answer changed: %d %s", browser.Code, browser.Body.String())
		}
	}
	if strings.Contains(browser.Body.String(), "cleanup") || strings.Contains(browser.Body.String(), "sign_in_running") {
		t.Fatalf("the browser's answer changed: %s", browser.Body.String())
	}

	// A broken record costs the answer its sign-in alone, with a trace.
	logs.Reset()
	put("codex", "connection", `{"schema_version":"not a number"}`)
	broken := device()
	codex = decodeBody(t, broken)["integrations"].(map[string]any)["codex"].(map[string]any)
	wantKeys("codex, broken record", codex, "state", "reason_code", "can_launch", "check_running")
	if broken.Code != http.StatusOK || codex["state"] != "unavailable" || codex["reason_code"] != "connection_metadata_invalid" {
		t.Fatalf("broken record = %d %s", broken.Code, broken.Body.String())
	}
	if got := strings.Count(logs.String(), `"event":"api_operation_failed"`); got != 1 || !strings.Contains(logs.String(), `"operation":"read_the_Codex_sign-in_for_a_device"`) {
		t.Fatalf("%d traces of the unread sign-in: %s", got, logs.String())
	}

	// Without the status itself there is no answer.
	store.mu.Lock()
	store.readErr = errors.New("dial " + mobileSecret)
	store.mu.Unlock()
	wantError(t, device(), http.StatusServiceUnavailable, "dependency_unavailable")
}

func TestMobileSessionTwoFactor(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	var signedIn struct {
		Token string `json:"token"`
	}
	login := f.serve(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody(f.nextRecovery())))
	if err := json.Unmarshal(login.Body.Bytes(), &signedIn); err != nil || login.Code != http.StatusOK {
		t.Fatalf("sign-in = %d %s", login.Code, login.Body.String())
	}
	result := f.serve(withBearer(httptest.NewRequest(http.MethodGet, mobileSessionPath, nil), signedIn.Token))
	view := decodeBody(t, result)["two_factor"].(map[string]any)
	if got := slices.Sorted(maps.Keys(view)); !slices.Equal(got, []string{"connected_at", "enabled", "last_used_at", "recovery_codes_generated_at", "recovery_codes_remaining"}) ||
		view["enabled"] != true || view["recovery_codes_remaining"] != float64(len(f.recovery)-f.used) {
		t.Fatalf("two_factor = %v", view)
	}
	for name, test := range map[string]struct {
		mfa  *auth.ActiveMFA
		want string
	}{
		"off":        {nil, `{"enabled":false,"recovery_codes_remaining":0}`},
		"old record": {&auth.ActiveMFA{Ciphertext: []byte("secret"), Generation: 7, LastAcceptedStep: 8}, `{"enabled":true,"recovery_codes_remaining":0}`},
	} {
		if got, _ := json.Marshal(viewTwoFactor(test.mfa)); string(got) != test.want {
			t.Fatalf("%s = %s, want %s", name, got, test.want)
		}
	}
}

// A device reads the icons and hears of one saved in the browser.
// A recovery code used in the browser or on another device reaches it too.
func TestMobileIconsAndSettingsEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, err := workspace.NewManager(t.Context(), &mobileWorkspaceSource{}, workspace.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		saved, err := integrationicons.Normalize(syntheticIcon(t, 25))
		if err != nil {
			t.Fatal(err)
		}
		f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
			cfg.Workspace = manager
			cfg.IntegrationIcons = integrationicons.New(&iconFixture{values: map[string]integrationicons.Image{"gitlab": saved}}, nil, auth.OwnerID)
		})
		f.service.SetAccountNotifier(func(owner string) { manager.NotifySettings(owner, workspace.SettingsAccount) })
		token := f.signIn()
		get := func(path string) *httptest.ResponseRecorder {
			return f.serve(withBearer(httptest.NewRequest(http.MethodGet, path, nil), token))
		}
		phone, err := manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(token))
		if err != nil {
			t.Fatal(err)
		}
		defer phone.Close()
		heard := func() []string {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var ids []string
			for {
				frame, err := phone.NextFrame(ctx)
				if err != nil {
					return ids
				}
				var got deviceFrame
				if json.Unmarshal(frame.Payload, &got) == nil && got.Kind == "settings" {
					ids = append(ids, got.ID)
				}
			}
		}

		list := get(integrationIconsPath)
		var icons []integrationIconMetadata
		if err := json.Unmarshal(list.Body.Bytes(), &icons); err != nil || list.Code != http.StatusOK || len(icons) != 6 {
			t.Fatalf("icons = %d %s", list.Code, list.Body.String())
		}
		index := slices.IndexFunc(icons, func(icon integrationIconMetadata) bool { return icon.Service == "gitlab" })
		if !icons[index].Custom || icons[index].Version != saved.Version {
			t.Fatalf("gitlab = %+v", icons[index])
		}
		if image := get(icons[index].URL); image.Code != http.StatusOK || !bytes.Equal(image.Body.Bytes(), saved.PNG) || !strings.HasPrefix(image.Header().Get("Cache-Control"), "private") {
			t.Fatalf("image = %d %v", image.Code, image.Header())
		}
		if avatar := get(ownerAvatarPath); avatar.Code != http.StatusOK || !strings.Contains(avatar.Body.String(), `"custom":false,"url":""`) {
			t.Fatalf("avatar = %d %s", avatar.Code, avatar.Body.String())
		}
		upload := func(raw []byte) *http.Request {
			return httptest.NewRequest(http.MethodPut, integrationIconsPath+"/github", bytes.NewReader(raw))
		}
		if got := heard(); len(got) != 0 {
			t.Fatalf("reads sent %q", got)
		}

		wantError(t, f.serve(withBrowser(upload([]byte("not an image")), f.browser, true)), http.StatusUnsupportedMediaType, "icon_format")
		if got := heard(); len(got) != 0 {
			t.Fatalf("a refused icon sent %q", got)
		}
		for _, request := range []*http.Request{upload(syntheticIcon(t, 3)), httptest.NewRequest(http.MethodDelete, integrationIconsPath+"/github", nil)} {
			if response := f.serve(withBrowser(request, f.browser, true)); response.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", request.Method, response.Code, response.Body.String())
			}
			if got := heard(); !slices.Equal(got, []string{"icons"}) {
				t.Fatalf("%s sent %q", request.Method, got)
			}
		}

		// Another device signs in with a recovery code.
		if login := f.serve(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody(f.nextRecovery()))); login.Code != http.StatusOK {
			t.Fatalf("sign-in = %d %s", login.Code, login.Body.String())
		}
		if got := heard(); !slices.Equal(got, []string{"account"}) {
			t.Fatalf("a used recovery code sent %q", got)
		}
		time.Sleep(time.Second)
		if _, err := f.service.RegenerateRecoveryCodes(t.Context(), f.browserPrincipal()); err != nil {
			t.Fatal(err)
		}
		if got := heard(); !slices.Equal(got, []string{"account"}) {
			t.Fatalf("new recovery codes sent %q", got)
		}
	})
}
