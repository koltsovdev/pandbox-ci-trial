package docker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/api/types/registry"
)

func TestServiceImagePullCredentialsAreAnExplicitInput(t *testing.T) {
	hub := "docker.io/library/mongo@" + testLocalImage("a").ImageID
	private := "ghcr.io/example/mongo@" + testLocalImage("a").ImageID
	encode := func(user, password string) string {
		return base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	}
	for _, test := range []struct {
		name, image, config string
		noFile              bool
		reason, user        string
		pulls               int
	}{
		{name: "absent config is an anonymous Hub pull", image: hub, noFile: true, pulls: 1},
		{name: "absent config is an anonymous pull elsewhere too", image: private, noFile: true, pulls: 1},
		{name: "empty auths is an anonymous Hub pull", image: hub, config: `{"auths":{}}`, pulls: 1},
		{name: "standard Hub key", image: hub, config: `{"auths":{"https://index.docker.io/v1/":{"auth":"` + encode("hub-user", "secret") + `"}}}`, user: "hub-user", pulls: 1},
		{name: "short Hub key", image: hub, config: `{"auths":{"docker.io":{"auth":"` + encode("short-user", "secret") + `"}}}`, user: "short-user", pulls: 1},
		{name: "covered private registry", image: private, config: `{"auths":{"https://ghcr.io":{"username":"ghcr-user","password":"secret"}}}`, user: "ghcr-user", pulls: 1},
		{name: "uncovered private registry", image: private, config: `{"auths":{"https://index.docker.io/v1/":{"auth":"` + encode("hub-user", "secret") + `"}}}`, reason: appRuntime.RegistryCredentialsMissing},
		{name: "malformed JSON", image: hub, config: `{"auths":`, reason: appRuntime.RegistryCredentialsInvalid},
		{name: "auths is not an object", image: hub, config: `{"auths":[]}`, reason: appRuntime.RegistryCredentialsInvalid},
		{name: "null config", image: hub, config: `null`, reason: appRuntime.RegistryCredentialsInvalid},
		{name: "array config", image: hub, config: `[]`, reason: appRuntime.RegistryCredentialsInvalid},
		{name: "undecodable auth", image: hub, config: `{"auths":{"https://index.docker.io/v1/":{"auth":"not base64"}}}`, reason: appRuntime.RegistryCredentialsInvalid},
		{name: "entry without credentials", image: hub, config: `{"auths":{"https://index.docker.io/v1/":{}}}`, reason: appRuntime.RegistryCredentialsInvalid},
		{name: "credential store", image: hub, config: `{"auths":{"https://index.docker.io/v1/":{}},"credsStore":"desktop"}`, reason: appRuntime.RegistryCredentialsInvalid},
		{name: "credential helper for the registry", image: private, config: `{"credHelpers":{"ghcr.io":"gh"}}`, reason: appRuntime.RegistryCredentialsInvalid},
		{name: "unreadable config", image: hub, reason: appRuntime.RegistryCredentialsInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			switch {
			case test.noFile:
			case test.config == "":
				if err := os.Mkdir(filepath.Join(directory, "config.json"), 0o700); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(filepath.Join(directory, "config.json"), []byte(test.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			engine := &unavailableRegistryEngine{localImageTestEngine: localImageTestEngine{imageErr: errdefs.ErrNotFound}}
			runtime := &Runtime{engine: engine}
			_, err := runtime.EnsureImageWithCredentials(t.Context(), test.image, "linux/amd64", RegistryCredentials{ConfigDir: directory})
			if engine.pulls != test.pulls {
				t.Fatalf("pulls=%d want %d, err=%v", engine.pulls, test.pulls, err)
			}
			if test.reason != "" {
				var fault *appRuntime.ProvisioningFault
				if !errors.As(err, &fault) || fault.Reason != test.reason || fault.Cause == nil {
					t.Fatalf("error=%v, want reason %s with a safe cause", err, test.reason)
				}
				if strings.Contains(fault.Cause.Error(), "secret") || strings.Contains(fault.Cause.Error(), "{") {
					t.Fatalf("diagnostic exposes configuration content: %q", fault.Cause)
				}
				return
			}
			if test.user == "" {
				if engine.auth[0] != "" {
					t.Fatalf("anonymous pull sent credentials %q", engine.auth[0])
				}
				return
			}
			decoded, decodeErr := base64.URLEncoding.DecodeString(engine.auth[0])
			var auth registry.AuthConfig
			if decodeErr != nil || json.Unmarshal(decoded, &auth) != nil || auth.Username != test.user || auth.Password != "secret" || auth.Auth != "" {
				t.Fatalf("Engine did not receive decoded credentials: %+v %v", auth, decodeErr)
			}
		})
	}
}

func TestAnonymousPullIgnoresTheProcessDockerConfig(t *testing.T) {
	// The Manager has no credential input. Its process environment must not
	// turn into one.
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "config.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", directory)
	engine := &unavailableRegistryEngine{localImageTestEngine: localImageTestEngine{imageErr: errdefs.ErrNotFound}}
	runtime := &Runtime{engine: engine}
	if _, err := runtime.EnsureImage(t.Context(), "docker.io/library/mongo@"+testLocalImage("a").ImageID, "linux/amd64"); engine.pulls != 1 || engine.auth[0] != "" {
		t.Fatalf("anonymous pull read the environment: %v pulls=%d", err, engine.pulls)
	}
}
