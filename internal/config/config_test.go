package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestLoadFixedDefaults(t *testing.T) {
	cfg, err := Load(func(key string) string {
		if key == "PANDBOX_ENCRYPTION_KEY" {
			return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != "127.0.0.1:8080" || cfg.WebDir != "web/dist" || !cfg.CookieSecure ||
		cfg.MongoURI != "mongodb://127.0.0.1:27017/pandbox" || cfg.MongoConnectTimeout != 10*time.Second ||
		cfg.ReadinessTimeout != 2*time.Second || cfg.ShutdownTimeout != 10*time.Second ||
		cfg.StorageTransferTimeout != 40*time.Second || cfg.MaxHeaderBytes != 1<<20 ||
		cfg.MaxExecutions != 100 || cfg.MaxTerminals != 8 || cfg.LifecycleWorkers != 4 ||
		cfg.LifecycleQueueItems != 256 || cfg.ToolArtifactQueue != 64 || cfg.RuntimeScrollbackLines != 10_000 ||
		cfg.RuntimeClientQueueBytes != 2<<20 || cfg.RuntimeWorkQueueBytes != 2<<20 ||
		cfg.RuntimeWorkQueueItems != 64 || cfg.RuntimeLiveBacklogBytes != 2<<20 ||
		cfg.RuntimeParserReplayBytes != 4<<20 || cfg.ExecutionOutputStorageLimit != 1<<30 {
		t.Fatal("installed product defaults differ")
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "runtime-agent", "src", "agent.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(fmt.Sprintf(`const DEFAULT_MAX_EXECUTIONS = %d;`, cfg.MaxExecutions)).Match(data) {
		t.Fatal("execution default differs in direct runtime startup")
	}
}

func TestCookieSecurityFromInstalledOrigin(t *testing.T) {
	for _, test := range []struct {
		origin  string
		secure  bool
		invalid bool
	}{
		{origin: "https://pandbox.example", secure: true},
		{origin: "http://127.0.0.1:8080"},
		{origin: "https://pandbox.example/path", invalid: true},
		{origin: "https://user:secret@pandbox.example", invalid: true},
	} {
		t.Run(test.origin, func(t *testing.T) {
			cfg, err := Load(func(key string) string {
				switch key {
				case "PANDBOX_ENCRYPTION_KEY":
					return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
				case "PANDBOX_PUBLIC_ORIGIN":
					return test.origin
				}
				return ""
			})
			if (err != nil) != test.invalid || err == nil && cfg.CookieSecure != test.secure {
				t.Fatalf("cookie policy mismatch: secure=%t, err=%v", cfg.CookieSecure, err)
			}
		})
	}
}

func TestLoadMongoRefusesAliasOnlyWithoutChangingDatabase(t *testing.T) {
	env := map[string]string{"MONGO_URI": "mongodb://shared-mongo:27017/pandbox"}
	getenv := func(name string) string { return env[name] }
	if uri, _, err := LoadMongo(getenv); uri != "" || err == nil ||
		!strings.Contains(err.Error(), "set PANDBOX_MONGO_URI") {
		t.Fatalf("alias-only configuration was not refused: %v", err)
	}
	env["PANDBOX_MONGO_URI"] = "mongodb://canonical:27017/pandbox"
	if uri, _, err := LoadMongo(getenv); err != nil || uri != env["PANDBOX_MONGO_URI"] {
		t.Fatalf("canonical Mongo URI was not preserved: %v", err)
	}
}

func TestLoadResourceLabels(t *testing.T) {
	labels, err := LoadResourceLabels(func(key string) string {
		if key == ResourceLabelsEnvironment {
			return `{"io.pandbox.resource.owner":"consumer","io.pandbox.resource.fence":"attempt"}`
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if labels["io.pandbox.resource.owner"] != "consumer" || labels["io.pandbox.resource.fence"] != "attempt" {
		t.Fatalf("labels = %#v", labels)
	}
	for _, raw := range []string{`{"":"owner"}`, `{"owner":""}`, `{invalid`} {
		if _, err := LoadResourceLabels(func(string) string { return raw }); err == nil {
			t.Fatalf("accepted invalid resource labels %q", raw)
		}
	}
}

func TestLoadRequiresGetenv(t *testing.T) {
	if _, err := Load(nil); err == nil {
		t.Fatal("Load(nil) error = nil, want error")
	}
}

func TestLoadConfiguresVersionedToolBundles(t *testing.T) {
	cfg, err := Load(func(name string) string {
		switch name {
		case "PANDBOX_ENCRYPTION_KEY":
			return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
		case "PANDBOX_TOOL_PLATFORM":
			return "linux/arm64"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ToolPlatform != "linux/arm64" {
		t.Fatalf("tool catalog config = %+v", cfg)
	}
}

func TestLoadRequiresEncryptionKey(t *testing.T) {
	for _, key := range []string{"", "not-base64", "c2hvcnQ="} {
		if _, err := Load(func(name string) string {
			if name == "PANDBOX_ENCRYPTION_KEY" {
				return key
			}
			return ""
		}); err == nil {
			t.Errorf("Load() with key %q succeeded", key)
		}
	}
}

func TestLoadReadsEncryptionKeyFileBeforeEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pandbox.key")
	if err := os.WriteFile(path, []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(func(name string) string {
		switch name {
		case "PANDBOX_ENCRYPTION_KEY_FILE":
			return path
		case "PANDBOX_ENCRYPTION_KEY":
			return "invalid"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.EncryptionKey) != 32 {
		t.Fatalf("EncryptionKey length = %d", len(cfg.EncryptionKey))
	}
}
