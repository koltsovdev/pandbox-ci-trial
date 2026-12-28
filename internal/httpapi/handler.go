package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"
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
		if cfg.OutputStorage != nil {
			outputStorageAPI{policy: cfg.OutputStorage, auth: authEndpoints}.register(mux)
		}
		if cfg.ConversationHistory != nil {
			conversationHistoryAPI{history: cfg.ConversationHistory, auth: authEndpoints}.register(mux)
		}
		if cfg.TimeZoneSettings != nil {
			timeZoneAPI{store: cfg.TimeZoneSettings, auth: authEndpoints}.register(mux)
		}
		if cfg.GitIdentitySettings != nil {
			gitIdentityAPI{store: cfg.GitIdentitySettings, auth: authEndpoints}.register(mux)
		}
		if cfg.WorkspaceLimits != nil {
			workspaceLimitsAPI{service: cfg.WorkspaceLimits, auth: authEndpoints}.register(mux)
		}
		if cfg.RecapDefaults != nil {
			registerRecapDefaults(mux, authEndpoints, cfg.RecapDefaults)
		}
		if questions, ok := cfg.Conversations.(QuestionService); ok {
			questionAPI{service: questions, auth: authEndpoints}.register(mux)
		}
		if cfg.SandboxCount != nil {
			registerSandboxCount(mux, authEndpoints, cfg.SandboxCount)
		}
		if cfg.SandboxNames != nil {
			registerSandboxNames(mux, authEndpoints, cfg.SandboxNames)
		}
		if cfg.OwnerViewSettings != nil {
			registerOwnerView(mux, authEndpoints, cfg.OwnerViewSettings)
		}
		if cfg.ThemeSettings != nil {
			themeAPI{store: cfg.ThemeSettings, auth: authEndpoints}.register(mux)
		}
		if cfg.ReleaseUpdates != nil {
			registerReleaseUpdates(mux, authEndpoints, cfg.ReleaseUpdates)
		}
		if cfg.IntegrationIcons.Store != nil {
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
		if cfg.Resources != nil {
			resourceAPI{service: cfg.Resources, sessions: sessionAPI{auth: authEndpoints, lifecycleCtx: cfg.LifecycleContext}}.register(mux)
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
				var statistics *statisticsFeed
				if cfg.Resources != nil {
					statistics = newStatisticsFeed(cfg.LifecycleContext, cfg.Resources, cfg.Storage)
				}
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
	return requestLogging(logger, securityHeaders(withLifecycleContext(cfg.LifecycleContext, gate))), mux, nil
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

func spaHandler(webDir string) http.Handler {
	root := os.DirFS(webDir)
	files := http.FileServerFS(root)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if info, err := fs.Stat(root, name); err == nil && !info.IsDir() {
			files.ServeHTTP(w, r)
			return
		}
		index, err := fs.ReadFile(root, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(index)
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
	if observer, ok := w.(interface{ observeJSON(any) }); ok {
		observer.observeJSON(value)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
