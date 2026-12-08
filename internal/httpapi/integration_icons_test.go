package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
)

type iconFixture struct {
	values       map[string]integrationicons.Image
	loadErr      error
	imageReads   int
	versionReads int
}

func (f *iconFixture) IntegrationIconVersions(context.Context, string) (map[string]string, error) {
	f.versionReads++
	versions := make(map[string]string)
	for key, value := range f.values {
		versions[key] = value.Version
	}
	return versions, nil
}
func (f *iconFixture) LoadIntegrationIcon(_ context.Context, owner, service string) (integrationicons.Image, error) {
	f.imageReads++
	if owner != auth.OwnerID {
		return integrationicons.Image{}, errors.New("wrong icon owner")
	}
	return f.values[service], f.loadErr
}
func (f *iconFixture) SaveIntegrationIcon(_ context.Context, owner, service string, icon integrationicons.Image) error {
	if owner != auth.OwnerID {
		return errors.New("wrong icon owner")
	}
	f.values[service] = icon
	return nil
}
func (f *iconFixture) ResetIntegrationIcon(_ context.Context, owner, service string) error {
	if owner != auth.OwnerID {
		return errors.New("wrong icon owner")
	}
	delete(f.values, service)
	return nil
}

func syntheticIcon(t *testing.T, red uint8) []byte {
	t.Helper()
	frame := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	frame.SetNRGBA(0, 0, color.NRGBA{R: red, B: 70, A: 255})
	var content bytes.Buffer
	if err := png.Encode(&content, frame); err != nil {
		t.Fatal(err)
	}
	return content.Bytes()
}

func TestIntegrationIconRoutes(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	credentials := &tokenActionStore{
		owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"),
			SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)},
	}
	authService, err := auth.NewService(credentials)
	if err != nil {
		t.Fatal(err)
	}
	const site = "https://pandbox.example"
	web := t.TempDir()
	if err := os.Mkdir(filepath.Join(web, "agent-icons"), 0700); err != nil {
		t.Fatal(err)
	}
	bundled := syntheticIcon(t, 1)
	for _, item := range []string{"claude.png", "codex.png", "unexpected.png"} {
		if err := os.WriteFile(filepath.Join(web, "agent-icons", item), bundled, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(web, "index.html"), []byte("spa fallback"), 0600); err != nil {
		t.Fatal(err)
	}
	savedCodex, err := integrationicons.Normalize(syntheticIcon(t, 25))
	if err != nil {
		t.Fatal(err)
	}
	fixture := &iconFixture{values: map[string]integrationicons.Image{"codex": savedCodex}, loadErr: errors.New("storage offline")}
	library := integrationicons.New(fixture, os.DirFS(web), auth.OwnerID)
	library.RefreshAgentImages(t.Context())
	handler, err := NewHandler(HandlerConfig{Readiness: NewReadiness(), Dependencies: dependencyCheckFunc(func(context.Context) error { return nil }),
		DependencyCheckTimeout: time.Second, Auth: authService, WebDir: web, PublicOrigin: site, IntegrationIcons: library})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, target, credential, origin, tag string, raw []byte, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, bytes.NewReader(raw))
		req.Header.Set("Origin", origin)
		req.Header.Set("If-None-Match", tag)
		req.Header.Set("Content-Type", "image/svg+xml")
		if len(raw) > integrationicons.MaxInput {
			req.ContentLength = -1
		}
		if credential == "cookie" {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			req.Header.Set("Authorization", credential)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, target, response.Code, want)
		}
		return response
	}
	metadata := func(response *httptest.ResponseRecorder) integrationIconMetadata {
		t.Helper()
		var result integrationIconMetadata
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	const root = integrationIconsPath
	agent, private := root+"/claude", root+"/github"
	call("GET", root, "", "", "", nil, 401)
	call("PUT", agent, "", site, "", nil, 401)
	call("PUT", agent, "Bearer execution-token", site, "", nil, 400)
	call("DELETE", agent, "cookie", "https://other.example", "", nil, 403)
	call("PUT", root+"/unknown", "cookie", site, "", nil, 404)

	var slots []integrationIconMetadata
	if err := json.Unmarshal(call("GET", root, "cookie", "", "", nil, 200).Body.Bytes(), &slots); err != nil || len(slots) != 6 {
		t.Fatalf("slot metadata: %+v %v", slots, err)
	}
	defaultClaude := library.Default("claude")
	cold := call("GET", "/agent-icons/claude.png?v="+defaultClaude.Version, "", "", `"`+defaultClaude.Version+`"`, nil, 200)
	if cold.Header().Get("Cache-Control") != "no-store" || !bytes.Equal(cold.Body.Bytes(), bundled) {
		t.Fatal("an unconfirmed startup image needs an uncached bundled fallback")
	}
	fixture.loadErr = nil
	library.RefreshAgentImages(t.Context())
	imageReads, versionReads := fixture.imageReads, fixture.versionReads
	assertNoReads := func() {
		t.Helper()
		if fixture.imageReads != imageReads || fixture.versionReads != versionReads {
			t.Fatalf("avatar requests read storage: image reads %d → %d, version reads %d → %d", imageReads, fixture.imageReads, versionReads, fixture.versionReads)
		}
	}
	for range 3 {
		codex := call("GET", "/agent-icons/codex.png?v="+savedCodex.Version, "", "", "", nil, 200)
		if !bytes.Equal(codex.Body.Bytes(), savedCodex.PNG) || library.AgentVersion(auth.OwnerID, "codex") != savedCodex.Version {
			t.Fatal("the persisted Codex image and Mattermost version must share the startup snapshot")
		}
		claude := call("HEAD", "/agent-icons/claude.png", "", "", "", nil, 200)
		if claude.Header().Get("ETag") != `"`+defaultClaude.Version+`"` || library.AgentVersion(auth.OwnerID, "claude") != defaultClaude.Version {
			t.Fatal("an empty persisted slot must use the bundled image and version")
		}
	}
	assertNoReads()
	first := metadata(call("PUT", agent, "cookie", site, "", syntheticIcon(t, 50), 200))
	if !first.Custom || first.Version == defaultClaude.Version || first.URL != "/agent-icons/claude.png?v="+first.Version {
		t.Fatalf("upload metadata: %+v", first)
	}
	tag := `"` + first.Version + `"`
	read := call("GET", first.URL, "", "", "", nil, 200)
	if !bytes.Equal(read.Body.Bytes(), fixture.values["claude"].PNG) || read.Header().Get("ETag") != tag ||
		read.Header().Get("Content-Type") != "image/png" || read.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(read.Header().Get("Cache-Control"), "max-age=") {
		t.Fatal("public icon bytes or cache headers differ")
	}
	for range 3 {
		call("GET", first.URL, "", "", "W/"+tag, nil, 304)
		if head := call("HEAD", first.URL, "", "", "", nil, 200); head.Body.Len() != 0 || head.Header().Get("ETag") != tag {
			t.Fatal("HEAD does not match GET")
		}
		if library.AgentVersion(auth.OwnerID, "claude") != first.Version {
			t.Fatal("Mattermost did not see the uploaded version")
		}
	}
	assertNoReads()
	if old := call("GET", "/agent-icons/claude.png", "", "", "", nil, 200); old.Header().Get("Cache-Control") != "public, no-cache" {
		t.Fatal("unversioned URL does not require revalidation")
	}
	for _, path := range []string{"/agent-icons", "/agent-icons/", "/agent-icons/unexpected.png", "/agent-icons/../index.html",
		"/agent-icons/%2e%2e/index.html", "/agent-icons/%63laude.png", "/agent-icons//claude.png"} {
		call("GET", path, "", "", "", nil, 404)
	}
	call("PUT", "/agent-icons/claude.png", "cookie", site, "", nil, 404)
	for _, attempt := range []struct {
		raw    []byte
		status int
		code   string
	}{
		{[]byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), 415, "icon_format"},
		{bundled[:40], 400, "icon_invalid"},
		{make([]byte, integrationicons.MaxInput+1), 413, "icon_too_large"},
	} {
		result := call("PUT", agent, "cookie", site, "", attempt.raw, attempt.status)
		if !strings.Contains(result.Body.String(), attempt.code) || fixture.values["claude"].Version != first.Version {
			t.Fatal("failed upload changed the active icon or returned the wrong code")
		}
	}
	second := metadata(call("PUT", agent, "cookie", site, "", syntheticIcon(t, 90), 200))
	if second.Version == first.Version {
		t.Fatal("replacement retained the old public URL")
	}
	for range 3 {
		stale := call("GET", first.URL, "", "", `"`+second.Version+`"`, nil, 200)
		if stale.Header().Get("Cache-Control") != "no-store" || !bytes.Equal(stale.Body.Bytes(), fixture.values["claude"].PNG) {
			t.Fatal("stale version did not return current bytes without caching")
		}
	}
	assertNoReads()
	fixture.loadErr = errors.New("storage offline")
	library.RefreshAgentImages(t.Context())
	imageReads = fixture.imageReads
	fallback := call("GET", second.URL, "", "", `"`+second.Version+`"`, nil, 200)
	if fallback.Header().Get("Cache-Control") != "no-store" || !bytes.Equal(fallback.Body.Bytes(), fixture.values["claude"].PNG) ||
		library.AgentVersion(auth.OwnerID, "claude") != second.Version {
		t.Fatal("a failed refresh must preserve the last known image and version")
	}
	assertNoReads()
	fixture.loadErr = nil

	other := metadata(call("PUT", private, "cookie", site, "", syntheticIcon(t, 120), 200))
	call("GET", other.URL, "", "", "", nil, 401)
	if read := call("GET", other.URL, "cookie", "", "", nil, 200); read.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatal("private icon requires private revalidation")
	}
	call("GET", other.URL, "cookie", "", `"`+other.Version+`"`, nil, 304)
	call("GET", agent+"/image", "cookie", "", "", nil, 404)
	for range 2 {
		reset := metadata(call("DELETE", agent, "cookie", site, "", nil, 200))
		if reset.Custom || reset.Version != defaultClaude.Version || fixture.values["github"].Version != other.Version {
			t.Fatal("reset did not restore the bundled version or touched a neighboring slot")
		}
	}
	reset := call("GET", "/agent-icons/claude.png?v="+defaultClaude.Version, "", "", "", nil, 200)
	if !bytes.Equal(reset.Body.Bytes(), bundled) || library.AgentVersion(auth.OwnerID, "claude") != defaultClaude.Version {
		t.Fatal("reset did not restore the bundled public image and version immediately")
	}

	avatarSlot := root + "/owner"
	call("GET", ownerAvatarPath, "", "", "", nil, 401)
	call("GET", ownerAvatarPath, "Bearer execution-token", "", "", nil, 403)
	call("GET", avatarSlot+"/image", "cookie", "", "", nil, 404)
	call("PUT", avatarSlot, "", site, "", nil, 401)
	call("DELETE", avatarSlot, "cookie", "https://other.example", "", nil, 403)
	initial := metadata(call("GET", ownerAvatarPath, "cookie", "", "", nil, 200))
	if initial != (integrationIconMetadata{Service: integrationicons.OwnerAvatar}) {
		t.Fatalf("unset avatar = %+v", initial)
	}
	call("PUT", avatarSlot, "cookie", site, "", []byte("<svg/>"), 415)
	avatar := metadata(call("PUT", avatarSlot, "cookie", site, "", syntheticIcon(t, 150), 200))
	lookup := call("GET", ownerAvatarPath, "cookie", "", "", nil, 200)
	if !avatar.Custom || avatar.URL != avatarSlot+"/image?v="+avatar.Version || metadata(lookup) != avatar ||
		lookup.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("owner avatar metadata = %+v", avatar)
	}
	call("GET", avatar.URL, "", "", "", nil, 401)
	avatarTag := `"` + avatar.Version + `"`
	avatarImage := call("GET", avatar.URL, "cookie", "", "", nil, 200)
	if avatarImage.Header().Get("Cache-Control") != "private, no-cache" ||
		avatarImage.Header().Get("ETag") != avatarTag || !bytes.Equal(avatarImage.Body.Bytes(), fixture.values["owner"].PNG) {
		t.Fatal("owner avatar must use private revalidation and the stored PNG")
	}
	call("GET", avatar.URL, "cookie", "", avatarTag, nil, 304)
	call("GET", "/agent-icons/owner.png", "", "", "", nil, 404)
	call("HEAD", "/agent-icons/owner.png", "cookie", "", "", nil, 404)
	listing := call("GET", root, "cookie", "", "", nil, 200)
	if err := json.Unmarshal(listing.Body.Bytes(), &slots); err != nil || len(slots) != 6 || strings.Contains(listing.Body.String(), avatar.Version) {
		t.Fatal("owner avatar leaked into the six integration slots")
	}
	if got := metadata(call("DELETE", avatarSlot, "cookie", site, "", nil, 200)); got != initial {
		t.Fatalf("reset did not restore the owner's initial: %+v", got)
	}
	call("GET", avatar.URL, "cookie", "", "", nil, 404)
}

func TestIntegrationIconUploadDoesNotQueueAThirdBody(t *testing.T) {
	api := integrationIconAPI{uploads: make(chan struct{}, 2)}
	api.uploads <- struct{}{}
	api.uploads <- struct{}{}
	req := httptest.NewRequest(http.MethodPut, integrationIconsPath+"/claude", strings.NewReader("unread body"))
	req.SetPathValue("service", "claude")
	response := httptest.NewRecorder()
	api.upload(response, req, auth.OwnerID)
	left := make([]byte, len("unread body"))
	_, err := req.Body.Read(left)
	if response.Code != http.StatusTooManyRequests || err != nil || string(left) != "unread body" {
		t.Fatalf("busy upload consumed the body or returned %d", response.Code)
	}
}
