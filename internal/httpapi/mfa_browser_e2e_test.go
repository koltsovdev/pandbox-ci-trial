//go:build e2e

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	workspaceDomain "github.com/koltsovdev/pandbox/internal/workspace"
	"github.com/pquerna/otp/totp"
)

const browserMFASecret = "JBSWY3DPEHPK3PXP"
const browserMFACookie = "isolated-mfa-browser-session"

// Only persistence and resource inventory are fixtures. Authentication policy,
// middleware, verification, session rotation and Workspace HTTP are production.
type browserMFAStore struct {
	tokenActionStore
	mu sync.Mutex
}

func (s *browserMFAStore) OwnerByID(ctx context.Context, id string) (auth.Owner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenActionStore.OwnerByID(ctx, id)
}
func (s *browserMFAStore) WebSessionByTokenHash(ctx context.Context, hash string, now time.Time) (auth.WebSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenActionStore.WebSessionByTokenHash(ctx, hash, now)
}
func (s *browserMFAStore) ReplaceOwnerCAS(ctx context.Context, revision int64, owner auth.Owner) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenActionStore.ReplaceOwnerCAS(ctx, revision, owner)
}
func (s *browserMFAStore) RotateWebSession(ctx context.Context, hash string, value auth.WebSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenActionStore.RotateWebSession(ctx, hash, value)
}

type browserMFAInventory struct{}

func (browserMFAInventory) ListSessions(context.Context, string) ([]session.Record, error) {
	return []session.Record{}, nil
}
func (browserMFAInventory) ListTerminals(context.Context, string, string) ([]terminal.Record, int, string, error) {
	return []terminal.Record{}, 8, "", nil
}

func TestBrowserMFARecoveryLocal(t *testing.T) {
	if os.Getenv("PANDBOX_TEST_BROWSER_LOCAL") != "1" {
		t.Skip("explicit local browser helper; CI owns the lifecycle subtest")
	}
	runMFABrowserRecovery(t, t.Context(), os.Getenv("PANDBOX_TEST_WEB_DIR"), "")
}

func runMFABrowserRecovery(t *testing.T, parent context.Context, webDir, image string) {
	t.Helper()
	local := os.Getenv("PANDBOX_TEST_BROWSER_LOCAL") == "1"
	if webDir == "" || (!local && image == "") {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MFA browser requires the existing built web and browser harness")
		}
		t.Skip("built web and browser harness required")
	}
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	server := newMFABrowserServer(t, ctx, webDir)
	defer server.Close()
	if local {
		runLocalMFABrowser(t, ctx, server.URL, webDir)
		return
	}
	runBrowserScenario(t, ctx, browserScenario{image, server.URL, browserMFACookie, "mfa-recovery.mjs", "PANDBOX_MFA_RECOVERY_PASS"})
}

func newMFABrowserServer(t *testing.T, ctx context.Context, webDir string) *httptest.Server {
	t.Helper()
	service := browserMFAService(t)
	manager, err := workspaceDomain.NewManager(ctx, browserMFAInventory{}, workspaceDomain.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	owner := authAPI{service: service, limiter: newAttemptLimiter()}
	mux := http.NewServeMux()
	owner.register(mux)
	protected := func(body any) http.HandlerFunc {
		return owner.requireOwner(func(w http.ResponseWriter, _ *http.Request, _ auth.Owner) { writeJSON(w, http.StatusOK, body) })
	}
	mux.HandleFunc("GET /api/v1/integrations", protected(map[string]any{"integrations": map[string]any{"gitlab": false, "codex_connection": map[string]string{"state": "not_connected"}}}))
	mux.HandleFunc("GET /v1/tools", protected(map[string]any{"tools": []any{}}))
	mux.HandleFunc("GET /api/v1/integrations/codex/login/current", owner.requireOwner(func(w http.ResponseWriter, _ *http.Request, _ auth.Owner) { w.WriteHeader(http.StatusNoContent) }))
	workspaceAPI{manager: manager, sessions: sessionAPI{auth: owner}}.register(mux)
	mux.HandleFunc("GET /fixture/factor", func(w http.ResponseWriter, _ *http.Request) {
		code, err := totp.GenerateCode(browserMFASecret, time.Now())
		if err != nil {
			t.Error(err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"code": code})
	})
	mux.Handle("/", http.FileServer(http.Dir(webDir)))
	return httptest.NewServer(mux)
}

func browserMFAService(t *testing.T) *auth.Service {
	t.Helper()
	now := time.Now().UTC()
	expired := now.Add(-25 * time.Hour)
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cipher.Seal([]byte(browserMFASecret), []byte("pandbox:mfa:owner:active:1"))
	if err != nil {
		t.Fatal(err)
	}
	store := &browserMFAStore{tokenActionStore: tokenActionStore{
		owner:   auth.Owner{ID: auth.OwnerID, Username: "browser-owner", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Ciphertext: encrypted, Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", browserMFACookie), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: expired, PasswordVerifiedAt: expired, MFAVerifiedAt: &expired, ExpiresAt: now.Add(time.Hour)},
	}}
	service, err := auth.NewServiceWithCipher(store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func runLocalMFABrowser(t *testing.T, ctx context.Context, url, webDir string) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join(webDir, "../e2e/mfa-recovery.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "node", script)
	command.Env = append(os.Environ(), "PANDBOX_E2E_BASE_URL="+url, "PANDBOX_E2E_COOKIE_VALUE="+browserMFACookie)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("MFA browser failed: %v\n%s", err, output)
	}
	t.Log(string(output))
}
