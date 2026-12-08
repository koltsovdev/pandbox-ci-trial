package config

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/installation"
)

const ResourceLabelsEnvironment = "PANDBOX_RESOURCE_LABELS"

const (
	ToolArtifactQueue        = 64
	MongoConnectTimeout      = 10 * time.Second
	StorageTransferTimeout   = 40 * time.Second
	ReadinessTimeout         = 2 * time.Second
	ShutdownTimeout          = 10 * time.Second
	MaxHeaderBytes           = 1 << 20
	MaxExecutions            = 100
	MaxTerminals             = 8
	LifecycleWorkers         = 4
	LifecycleQueueItems      = 256
	RuntimeScrollbackLines   = 10_000
	RuntimeClientQueueBytes  = 2 << 20
	RuntimeWorkQueueBytes    = 2 << 20
	RuntimeWorkQueueItems    = 64
	RuntimeLiveBacklogBytes  = 2 << 20
	RuntimeParserReplayBytes = 4 << 20
)

// LoadResourceLabels decodes deployment-neutral ownership metadata for every
// component that creates Docker resources.
func LoadResourceLabels(getenv Getenv) (map[string]string, error) {
	if getenv == nil {
		return nil, fmt.Errorf("getenv is required")
	}
	raw := strings.TrimSpace(getenv(ResourceLabelsEnvironment))
	if raw == "" {
		return nil, nil
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(raw), &labels); err != nil {
		return nil, parameterError(ResourceLabelsEnvironment, "invalid_resource_labels", fmt.Errorf("parse %s: %w", ResourceLabelsEnvironment, err))
	}
	for key, value := range labels {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
			return nil, parameterError(ResourceLabelsEnvironment, "invalid_resource_labels", fmt.Errorf("%s contains an empty label key or value", ResourceLabelsEnvironment))
		}
	}
	return labels, nil
}

type Getenv func(string) string

type Config struct {
	ListenAddr                  string
	WebDir                      string
	MongoURI                    string
	MongoConnectTimeout         time.Duration
	StorageTransferTimeout      time.Duration // the transfer of stored conversations to their current names at start, its one document check and index builds included
	ReadinessTimeout            time.Duration
	ShutdownTimeout             time.Duration
	ReadHeaderTimeout           time.Duration
	ReadTimeout                 time.Duration
	WriteTimeout                time.Duration
	IdleTimeout                 time.Duration
	MaxHeaderBytes              int
	EncryptionKey               []byte
	CookieSecure                bool
	PublicOrigin                string
	SandboxBaseImage            string
	ToolPlatform                string
	CodexCatalogURL             string
	GitLabCLICatalogURL         string
	ToolArtifactQueue           int
	MaxExecutions               int
	MaxTerminals                int
	LifecycleWorkers            int
	LifecycleQueueItems         int
	RuntimeScrollbackLines      int
	RuntimeClientQueueBytes     int
	ExecutionOutputStorageLimit int64
	RuntimeWorkQueueBytes       int
	RuntimeWorkQueueItems       int
	RuntimeLiveBacklogBytes     int
	RuntimeParserReplayBytes    int
	GitLabURL                   string
}

func Load(getenv Getenv) (Config, error) {
	if getenv == nil {
		return Config{}, fmt.Errorf("getenv is required")
	}
	mongoURI, mongoConnectTimeout, err := LoadMongo(getenv)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		ListenAddr:             valueOrDefault(getenv("PANDBOX_LISTEN_ADDR"), "127.0.0.1:8080"),
		WebDir:                 valueOrDefault(getenv("PANDBOX_WEB_DIR"), "web/dist"),
		MongoURI:               mongoURI,
		MongoConnectTimeout:    mongoConnectTimeout,
		ReadinessTimeout:       ReadinessTimeout,
		ShutdownTimeout:        ShutdownTimeout,
		StorageTransferTimeout: StorageTransferTimeout,
		ReadHeaderTimeout:      5 * time.Second,
		ReadTimeout:            30 * time.Second,
		// Streaming endpoints enforce their own idle/heartbeat deadlines. A
		// global write deadline would terminate otherwise healthy SSE streams.
		WriteTimeout:                0,
		IdleTimeout:                 60 * time.Second,
		MaxHeaderBytes:              MaxHeaderBytes,
		CookieSecure:                true,
		PublicOrigin:                strings.TrimSuffix(strings.TrimSpace(getenv("PANDBOX_PUBLIC_ORIGIN")), "/"),
		SandboxBaseImage:            valueOrDefault(getenv("PANDBOX_SANDBOX_BASE_IMAGE"), "pandbox-sandbox-base:dev"),
		ToolPlatform:                valueOrDefault(getenv("PANDBOX_TOOL_PLATFORM"), "linux/"+runtime.GOARCH),
		CodexCatalogURL:             valueOrDefault(getenv("PANDBOX_CODEX_CATALOG_URL"), "https://registry.npmjs.org/@openai%2Fcodex"),
		GitLabCLICatalogURL:         valueOrDefault(getenv("PANDBOX_GITLAB_CLI_CATALOG_URL"), "https://gitlab.com/api/v4/projects/gitlab-org%2Fcli/releases?per_page=100"),
		ToolArtifactQueue:           ToolArtifactQueue,
		MaxExecutions:               MaxExecutions,
		MaxTerminals:                MaxTerminals,
		LifecycleWorkers:            LifecycleWorkers,
		LifecycleQueueItems:         LifecycleQueueItems,
		RuntimeScrollbackLines:      RuntimeScrollbackLines,
		RuntimeClientQueueBytes:     RuntimeClientQueueBytes,
		ExecutionOutputStorageLimit: installation.DefaultExecutionOutputStorageLimit,
		RuntimeWorkQueueBytes:       RuntimeWorkQueueBytes,
		RuntimeWorkQueueItems:       RuntimeWorkQueueItems,
		RuntimeLiveBacklogBytes:     RuntimeLiveBacklogBytes,
		RuntimeParserReplayBytes:    RuntimeParserReplayBytes,
		GitLabURL:                   valueOrDefault(getenv("PANDBOX_GITLAB_URL"), "https://gitlab.com"),
	}
	keyParameter := "PANDBOX_ENCRYPTION_KEY"
	encodedKey := strings.TrimSpace(getenv(keyParameter))
	if keyFile := strings.TrimSpace(getenv("PANDBOX_ENCRYPTION_KEY_FILE")); keyFile != "" {
		keyParameter = "PANDBOX_ENCRYPTION_KEY_FILE"
		contents, readErr := os.ReadFile(keyFile)
		if readErr != nil {
			return Config{}, parameterError(keyParameter, "configuration_read_failed", fmt.Errorf("read PANDBOX_ENCRYPTION_KEY_FILE: %w", readErr))
		}
		encodedKey = strings.TrimSpace(string(contents))
	}
	key, keyErr := base64.StdEncoding.DecodeString(encodedKey)
	if keyErr != nil || len(key) != 32 {
		code := "invalid_encryption_key"
		if encodedKey == "" {
			code = "missing_encryption_key"
		}
		return Config{}, parameterError(keyParameter, code, fmt.Errorf("encryption key must be a base64-encoded 32-byte key"))
	}
	cfg.EncryptionKey = key
	if cfg.PublicOrigin != "" {
		origin, err := url.Parse(cfg.PublicOrigin)
		if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Hostname() == "" ||
			origin.User != nil || origin.Path != "" || origin.ForceQuery || origin.RawQuery != "" ||
			strings.Contains(cfg.PublicOrigin, "#") {
			return Config{}, parameterError("PANDBOX_PUBLIC_ORIGIN", "invalid_public_origin", fmt.Errorf("public origin must be an HTTP(S) origin without credentials, path, query or fragment"))
		}
		cfg.CookieSecure = origin.Scheme == "https"
	}
	if cfg.ToolPlatform != "linux/amd64" && cfg.ToolPlatform != "linux/arm64" {
		return Config{}, parameterError("PANDBOX_TOOL_PLATFORM", "unsupported_platform", fmt.Errorf("PANDBOX_TOOL_PLATFORM must be linux/amd64 or linux/arm64"))
	}
	return cfg, nil
}

func LoadMongo(getenv Getenv) (string, time.Duration, error) {
	if getenv == nil {
		return "", 0, fmt.Errorf("getenv is required")
	}
	uri := strings.TrimSpace(getenv("PANDBOX_MONGO_URI"))
	if uri == "" && strings.TrimSpace(getenv("MONGO_URI")) != "" {
		return "", 0, parameterError("PANDBOX_MONGO_URI", "mongo_uri_alias_removed", fmt.Errorf("MONGO_URI is no longer supported; set PANDBOX_MONGO_URI to the existing database URI"))
	}
	return valueOrDefault(uri, "mongodb://127.0.0.1:27017/pandbox"), MongoConnectTimeout, nil
}

func valueOrDefault(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return strings.TrimSpace(value)
}
