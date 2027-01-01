package httpapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/mobilefeed"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/observability/feedopen"
	"github.com/koltsovdev/pandbox/internal/openai"
	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

type Readiness struct {
	ready atomic.Bool
}

func NewReadiness() *Readiness {
	return &Readiness{}
}

func (r *Readiness) SetReady(ready bool) {
	if r != nil {
		r.ready.Store(ready)
	}
}

func (r *Readiness) Ready() bool {
	return r != nil && r.ready.Load()
}

type HandlerConfig struct {
	LifecycleContext       context.Context
	Readiness              *Readiness
	Dependencies           DependencyChecker
	DependencyCheckTimeout time.Duration
	WebDir                 string
	Auth                   *auth.Service
	Sessions               *session.Service
	Executions             *execution.Service
	Terminals              *terminal.Service
	Workspace              *workspace.Manager
	Repositories           RepositoryCatalog
	OutputStorage          OutputStoragePolicy
	ConversationHistory    ConversationHistory
	TimeZoneSettings       TimeZoneSettingsStore
	GitIdentitySettings    GitIdentitySettingsStore
	WorkspaceLimits        WorkspaceLimitsService
	RecapDefaults          RecapDefaultsStore
	SandboxCount           SandboxCountStore
	SandboxNames           SandboxNamesStore
	ThemeSettings          ThemeSettingsStore
	OwnerViewSettings      OwnerViewSettingsStore
	SessionGroups          SessionGroupsStore
	ReleaseUpdates         ReleaseUpdates
	IntegrationIcons       *integrationicons.Library
	Storage                StorageService
	// Conversations is optional; nil disables conversations and pair mode.
	Conversations  ConversationService
	MobileFeed     mobilefeed.Reader
	Mattermost     *mattermost.Service
	Telegram       *telegram.Service
	Resources      *resources.Service
	Integrations   *integrations.Service
	APIConnections *apiconnections.Service
	// Credentials and OpenAI together enable the per-user OpenAI key and
	// browser voice transcription; either nil disables both routes.
	Credentials *credentials.Service
	OpenAI      *openai.Client
	// VoiceAdmission is shared with the chat bots; nil gives the web its own.
	VoiceAdmission *openai.Admission
	Tools          interface {
		Catalog(context.Context, string) ([]tools.PublicTool, error)
		Search(context.Context, string, string, int, int) (tools.SearchResult, error)
	}
	Profiles        ProfileRepository
	ProfileCatalog  tools.ServiceConfig
	Diagnostics     *observability.Recorder
	PIDHistory      *observability.PIDHistory
	ToolDiagnostics interface {
		WorkerState(context.Context) (tools.WorkerState, error)
	}
	CookieSecure bool
	PublicOrigin string
	Logger       *slog.Logger
	// FeedOpens is optional; nil keeps feed opening timing off in the browser
	// and discards any sample a browser sends.
	FeedOpens feedopen.Sink
}

type DependencyChecker interface {
	Check(context.Context) error
}

func NewHandler(cfg HandlerConfig) (http.Handler, error) {
	handler, _, err := newRouter(cfg)
	return handler, err
}

// newRouter builds the handler and also returns its route registry: the
// ServeMux and every pattern registered on it, for the mobile route tests.
func newRouter(cfg HandlerConfig) (http.Handler, *routeRegistry, error) {
	if cfg.LifecycleContext == nil {
		cfg.LifecycleContext = context.Background()
	}
	if cfg.Readiness == nil {
		return nil, nil, errors.New("readiness is required")
	}
	if cfg.Dependencies == nil {
		return nil, nil, errors.New("dependency checker is required")
	}
	if cfg.DependencyCheckTimeout <= 0 {
		return nil, nil, errors.New("dependency check timeout must be positive")
	}

	if cfg.IntegrationIcons == nil {
		cfg.IntegrationIcons = integrationicons.New(nil, os.DirFS(cfg.WebDir), auth.OwnerID)
	}
	iconAPI := integrationIconAPI{icons: cfg.IntegrationIcons, uploads: make(chan struct{}, 2)}
	serveMux := http.NewServeMux()
	mux := &routeRegistry{mux: serveMux}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		if !cfg.Readiness.Ready() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
			return
		}
		checkCtx, cancel := context.WithTimeout(r.Context(), cfg.DependencyCheckTimeout)
		defer cancel()
		if err := cfg.Dependencies.Check(checkCtx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	if cfg.Auth != nil {
		authEndpoints := authAPI{service: cfg.Auth, cookieSecure: cfg.CookieSecure, publicOrigin: cfg.PublicOrigin, limiter: newAttemptLimiter(), feedOpens: cfg.FeedOpens}
		authEndpoints.register(mux)
		mobileAPI{auth: authEndpoints, available: mobileAccessAvailable(cfg.PublicOrigin)}.register(mux)
		registerMobileFeed(mux, cfg.MobileFeed)
		if cfg.Mattermost != nil {
			mattermostAPI{service: cfg.Mattermost, auth: authEndpoints}.register(mux)
		}
		if cfg.Telegram != nil {
			telegramAPI{service: cfg.Telegram, auth: authEndpoints}.register(mux)
		}
		registerBrowserDiagnostics(mux, authEndpoints)
		resourcesChanged := func(owner string) {
			if cfg.Workspace != nil {
				cfg.Workspace.NotifySettings(owner, workspace.SettingsResources)
			}
		}
		if cfg.OutputStorage != nil {
			outputStorageAPI{policy: cfg.OutputStorage, auth: authEndpoints, changed: resourcesChanged}.register(mux)
		}
		if cfg.ConversationHistory != nil {
			conversationHistoryAPI{history: cfg.ConversationHistory, auth: authEndpoints, changed: resourcesChanged}.register(mux)
		}
		// The settings of the Account page, open to a device.
		accountChanged := func(owner string) {
			if cfg.Workspace != nil {
				cfg.Workspace.NotifySettings(owner, workspace.SettingsAccount)
			}
		}
		if cfg.TimeZoneSettings != nil {
			timeZoneAPI{store: cfg.TimeZoneSettings, auth: authEndpoints, changed: accountChanged}.register(mux)
		}
		if cfg.GitIdentitySettings != nil {
			gitIdentityAPI{store: cfg.GitIdentitySettings, auth: authEndpoints, changed: accountChanged}.register(mux)
		}
		if cfg.WorkspaceLimits != nil {
			workspaceLimitsAPI{service: cfg.WorkspaceLimits, auth: authEndpoints}.register(mux)
		}
		if cfg.RecapDefaults != nil {
			registerRecapDefaults(mux, authEndpoints, cfg.RecapDefaults, accountChanged)
		}
		if questions, ok := cfg.Conversations.(QuestionService); ok {
			questionAPI{service: questions, auth: authEndpoints}.register(mux)
		}
		if cfg.SandboxCount != nil {
			registerSandboxCount(mux, authEndpoints, cfg.SandboxCount, resourcesChanged)
		}
		if cfg.SandboxNames != nil {
			registerSandboxNames(mux, authEndpoints, cfg.SandboxNames, accountChanged)
		}
		if cfg.OwnerViewSettings != nil {
			registerOwnerView(mux, authEndpoints, cfg.OwnerViewSettings, cfg.Workspace)
		}
		if cfg.SessionGroups != nil {
			registerSessionGroups(mux, authEndpoints, cfg.SessionGroups, cfg.Workspace)
		}
		if cfg.ThemeSettings != nil {
			themeAPI{store: cfg.ThemeSettings, auth: authEndpoints, changed: accountChanged}.register(mux)
		}
		if cfg.ReleaseUpdates != nil {
			registerReleaseUpdates(mux, authEndpoints, cfg.ReleaseUpdates, accountChanged)
		}
		if cfg.IntegrationIcons.Store != nil {
			if cfg.Workspace != nil {
				iconAPI.changed = func(owner string) { cfg.Workspace.NotifySettings(owner, workspace.SettingsIcons) }
			}
			iconAPI.register(mux, authEndpoints)
		}
		if cfg.Storage != nil {
			storageAPI{service: cfg.Storage, auth: authEndpoints}.register(mux)
		}
		if cfg.APIConnections != nil {
			profiles, _ := cfg.Profiles.(apiConnectionProfiles)
			var invalidate func(string)
			if cfg.Workspace != nil {
				invalidate = cfg.Workspace.Invalidate
			}
			apiConnectionAPI{service: cfg.APIConnections, profiles: profiles, profileView: profileAPI{store: cfg.Profiles, catalogConfig: cfg.ProfileCatalog}, auth: authEndpoints, invalidate: invalidate}.register(mux)
		}
		if cfg.Integrations != nil {
			integrationAPI{service: cfg.Integrations, auth: authEndpoints}.register(mux)
			agentAPI{status: cfg.Integrations.Status, sessions: sessionAPI{auth: authEndpoints}}.register(mux)
		}
		if cfg.Credentials != nil && cfg.OpenAI != nil {
			admission := cfg.VoiceAdmission
			if admission == nil {
				admission = openai.NewAdmission(openai.MaxConcurrentTranscriptions)
			}
			voiceAPI{auth: authEndpoints, credentials: cfg.Credentials, openai: cfg.OpenAI, slots: admission}.register(mux)
		}
		var statistics *statisticsFeed
		var latest *latestReadings
		if cfg.Resources != nil {
			if cfg.Sessions != nil {
				statistics = newStatisticsFeed(cfg.LifecycleContext, cfg.Resources, cfg.Storage)
				latest = newLatestReadings(cfg.LifecycleContext, statistics, cfg.WorkspaceLimits)
			}
			resourceAPI{service: cfg.Resources, feed: statistics, latest: latest, sessions: sessionAPI{service: cfg.Sessions, auth: authEndpoints, lifecycleCtx: cfg.LifecycleContext}}.register(mux)
		}
		if cfg.Diagnostics != nil {
			sessions := sessionAPI{auth: authEndpoints, lifecycleCtx: cfg.LifecycleContext}
			mux.HandleFunc("GET /v1/diagnostics", sessions.authorize("resources:read", func(w http.ResponseWriter, r *http.Request, _ string) {
				payload := map[string]any{"diagnostics": cfg.Diagnostics.Snapshot()}
				if cfg.ToolDiagnostics != nil {
					if state, err := cfg.ToolDiagnostics.WorkerState(r.Context()); err == nil {
						payload["tool_builder"] = state
					}
				}
				if cfg.Workspace != nil {
					payload["workspace"] = cfg.Workspace.Stats()
				}
				writeJSON(w, http.StatusOK, payload)
			}))
		}
		if cfg.Sessions != nil {
			sessions := sessionAPI{service: cfg.Sessions, auth: authEndpoints, lifecycleCtx: cfg.LifecycleContext, workspace: cfg.Workspace}
			sessions.register(mux)
			if cfg.Tools != nil {
				toolAPI{catalog: cfg.Tools, sessions: sessions, failureLog: &diagnostics.Window{QuietPeriod: 10 * time.Minute, MaxKeys: 2048}, readLog: &diagnostics.Window{}}.register(mux)
			}
			if cfg.Profiles != nil {
				profileAPI{store: cfg.Profiles, catalogConfig: cfg.ProfileCatalog, sessions: sessions}.register(mux)
				if preparation, ok := cfg.Profiles.(tools.PreparationStatusReader); ok {
					preparationAPI{store: preparation, catalogConfig: cfg.ProfileCatalog, sessions: sessions}.register(mux)
				}
			}
			if cfg.Executions != nil {
				executionAPI{service: cfg.Executions, sessions: sessions}.register(mux)
			}
			if cfg.Conversations != nil {
				conversations := conversationAPI{service: cfg.Conversations, sessions: sessions}
				if cfg.Profiles != nil {
					conversations.profiles = cfg.Profiles
				}
				if cfg.Mattermost != nil {
					conversations.mattermostLinks = cfg.Mattermost.LinkedConversations
				}
				if cfg.Telegram != nil {
					conversations.telegramLinks = cfg.Telegram.LinkedConversations
				}
				conversations.register(mux)
			}
			if cfg.Terminals != nil {
				terminalAPI{service: cfg.Terminals, sessions: sessions, workspace: cfg.Workspace}.register(mux)
			}
			if cfg.Workspace != nil {
				workspaceAPI{manager: cfg.Workspace, sessions: sessions, statistics: statistics}.register(mux)
			}
			if cfg.PIDHistory != nil {
				pidHistoryAPI{history: cfg.PIDHistory, sessions: sessions}.register(mux)
			}
			if cfg.Repositories != nil {
				repositoryAPI{client: cfg.Repositories, sessions: sessions}.register(mux)
			}
		}
	}
	// API namespaces must never fall through to the SPA. Keeping the reserved
	// /v1 prefix also makes version/path mistakes fail explicitly.
	mux.HandleFunc("GET /api", apiNotFound)
	mux.HandleFunc("GET /api/", apiNotFound)
	mux.HandleFunc("GET /v1", apiNotFound)
	mux.HandleFunc("GET /v1/", apiNotFound)
	if cfg.WebDir != "" {
		if info, err := os.Stat(cfg.WebDir); err == nil && info.IsDir() {
			mux.Handle("GET /", spaHandler(cfg.WebDir))
		}
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	// The mobile gate decides every request that carries a mobile credential
	// before the public images and the ServeMux see it.
	gate := mobileGate{service: cfg.Auth, mux: serveMux, available: mobileAccessAvailable(cfg.PublicOrigin), next: iconAPI.publicImages(serveMux)}
	return requestLoggingWithMetrics(logger, cfg.FeedOpens, securityHeaders(withLifecycleContext(cfg.LifecycleContext, gate))), mux, nil
}

func withLifecycleContext(lifecycle context.Context, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(lifecycle, cancel)
		defer func() { stop(); cancel() }()
		if lifecycle.Err() != nil {
			writeAPIError(w, http.StatusServiceUnavailable, "manager_unavailable", "Pandbox manager is stopping")
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func apiNotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": map[string]string{
			"code":    "not_found",
			"message": "API route not found",
		},
	})
}

func acceptsGzip(r *http.Request) bool {
	if r.Header.Get("Range") != "" || r.Header.Get("Upgrade") != "" {
		return false
	}
	for _, line := range r.Header.Values("Connection") {
		for token := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return false
			}
		}
	}
	wildcard := false
	for _, line := range r.Header.Values("Accept-Encoding") {
		for coding := range strings.SplitSeq(line, ",") {
			name, param, hasParam := strings.Cut(coding, ";")
			name = strings.TrimSpace(name)
			allowed := true
			if hasParam {
				key, value, _ := strings.Cut(param, "=")
				q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				allowed = strings.EqualFold(strings.TrimSpace(key), "q") && err == nil && q > 0 && q <= 1
			}
			if strings.EqualFold(name, "gzip") {
				return allowed
			}
			if name == "*" {
				wildcard = allowed
			}
		}
	}
	return wildcard
}

func negotiateGzip(h http.Header, r *http.Request) bool {
	h.Add("Vary", "Accept-Encoding")
	return h.Get("Content-Encoding") == "" && h.Get("Content-Disposition") == "" &&
		h.Get("Content-Range") == "" && len(h.Values("Set-Cookie")) == 0 && acceptsGzip(r)
}

// Avoid allocating the compressor's work buffers on each JSON poll.
var jsonCompressors = sync.Pool{New: func() any {
	zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return zw
}}

func gzipBytes(data []byte, zw *gzip.Writer) []byte {
	var buf bytes.Buffer
	zw.Reset(&buf)
	_, _ = zw.Write(data)
	_ = zw.Close()
	return buf.Bytes()
}

func setGzipHeaders(h http.Header, size int) {
	h.Set("Content-Encoding", "gzip")
	h.Set("Content-Length", strconv.Itoa(size))
	if !strings.HasPrefix(h.Get("ETag"), "W/") {
		h.Del("ETag")
	}
}

var hashedAsset = regexp.MustCompile(`^assets/(.*/)?[^/]+-[a-zA-Z0-9_-]{8}\.[^/]+$`)

// pageViewer is the frame in which the app shows an HTML file of an agent. That
// page runs its scripts, so this file has a policy of its own. The policy is
// written once, in the file, and the header repeats it.
const pageViewer = "page-viewer.html"

var pageViewerPolicy = regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)">`)

// pageViewerHandler answers 404 for a build without the file or without its
// policy: index.html must never stand in for it.
func pageViewerHandler(root fs.FS) http.Handler {
	page, err := fs.ReadFile(root, pageViewer)
	policy := pageViewerPolicy.FindSubmatch(page)
	if err != nil || policy == nil {
		return http.HandlerFunc(http.NotFound)
	}
	compressed := gzipBytes(page, gzip.NewWriter(io.Discard))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", string(policy[1])+"; frame-ancestors 'self'; sandbox allow-scripts")
		h.Del("X-Frame-Options") // frame-ancestors admits the app
		// A policy of content does not cover WebRTC; browsers that know this header do.
		h.Set("Connection-Allowlist", "()")
		h.Set("X-DNS-Prefetch-Control", "off")
		h.Set("Cache-Control", "no-store")
		// A part of the page is of no use, and it would refuse the compressed one.
		r = r.Clone(r.Context())
		r.Header.Del("Range")
		data := page
		if negotiateGzip(h, r) {
			data = compressed
			setGzipHeaders(h, len(data))
		}
		http.ServeContent(w, r, pageViewer, time.Time{}, bytes.NewReader(data))
	})
}

func spaHandler(webDir string) http.Handler {
	root := os.DirFS(webDir)
	viewer := pageViewerHandler(root)
	// Bound the cache by the built files, never by requested URLs. SPA routes
	// share the same index, and concurrent first reads compress it only once.
	compressed := make(map[string]func() ([]byte, error))
	_ = fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			switch path.Ext(name) {
			case ".js", ".css", ".html", ".svg", ".json":
				compressed[name] = sync.OnceValues(func() ([]byte, error) {
					data, err := fs.ReadFile(root, name)
					if err != nil {
						return nil, err
					}
					return gzipBytes(data, gzip.NewWriter(io.Discard)), nil
				})
			}
		}
		return nil
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name == pageViewer {
			viewer.ServeHTTP(w, r)
			return
		}
		info, err := fs.Stat(root, name)
		if err != nil || !info.Mode().IsRegular() {
			if name == "assets" || strings.HasPrefix(name, "assets/") {
				http.NotFound(w, r)
				return
			}
			name = "index.html"
			info, err = fs.Stat(root, name)
			if err != nil || !info.Mode().IsRegular() {
				http.NotFound(w, r)
				return
			}
		}
		h := w.Header()
		modTime := info.ModTime()
		if name == "index.html" {
			// After a rollback, a newer cached index can reference missing assets.
			modTime = time.Time{}
			h.Set("Cache-Control", "no-cache")
		} else if hashedAsset.MatchString(name) {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		// Both representations share Last-Modified. Resuming a download
		// could splice bytes from different encodings.
		if compressed[name] != nil && r.Header.Get("Range") != "" {
			r = r.Clone(r.Context())
			r.Header.Del("Range")
		}
		if load := compressed[name]; load != nil && negotiateGzip(h, r) {
			if data, err := load(); err == nil {
				setGzipHeaders(h, len(data))
				http.ServeContent(w, r, name, modTime, bytes.NewReader(data))
				return
			}
		}
		file, err := root.Open(name)
		if err != nil {
			h.Del("Cache-Control")
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		http.ServeContent(w, r, name, modTime, file.(io.ReadSeeker))
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	var request *http.Request
	if response, ok := w.(*jsonResponse); ok {
		w, request = response.ResponseWriter, response.request
	}
	if observer, ok := w.(interface{ observeJSON(any) }); ok {
		observer.observeJSON(value)
	}
	if status == http.StatusNotModified || status == http.StatusNoContent {
		if request != nil && status == http.StatusNotModified {
			w.Header().Add("Vary", "Accept-Encoding")
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if request != nil && status == http.StatusOK {
		accepted := negotiateGzip(w.Header(), request)
		if accepted || request.Method == http.MethodHead {
			writeJSONBody(w, request, value, accepted)
			return
		}
	}
	w.WriteHeader(status)
	if request != nil && request.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(value)
}

func writeJSONBody(w http.ResponseWriter, r *http.Request, value any, gzipAccepted bool) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(value); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	data := buf.Bytes()
	if gzipAccepted && len(data) >= 1024 {
		zw := jsonCompressors.Get().(*gzip.Writer)
		data = gzipBytes(data, zw)
		zw.Reset(io.Discard)
		jsonCompressors.Put(zw)
		setGzipHeaders(w.Header(), len(data))
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
