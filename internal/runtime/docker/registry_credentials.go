package docker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/distribution/reference"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/api/types/registry"
)

// RegistryCredentials is the explicit, optional credential input of an image
// pull: the operator's Docker configuration directory. The zero value and a
// directory without config.json pull anonymously, like a Docker client that
// never logged in. A config.json that is present but unusable stops the pull
// before any registry call.
type RegistryCredentials struct {
	ConfigDir string
}

const dockerHubHost = "docker.io"

// Docker clients write Docker Hub credentials under any of these spellings.
var dockerHubAliases = []string{"index.docker.io", "registry-1.docker.io"}

type dockerConfigFile struct {
	Auths       map[string]json.RawMessage `json:"auths"`
	CredsStore  string                     `json:"credsStore"`
	CredHelpers map[string]string          `json:"credHelpers"`
}

// authorization is the Engine's X-Registry-Auth value for a pull of named;
// empty means an anonymous pull.
func (c RegistryCredentials) authorization(named reference.Named) (string, error) {
	host := registryHost(reference.Domain(named))
	config, found, err := c.load()
	if err != nil || !found {
		return "", err
	}
	if config.delegates(host) {
		return "", credentialsInvalid("the Docker config.json keeps credentials in a credential helper, which the Worker cannot run")
	}
	entry, found := config.entry(host)
	if !found && host == dockerHubHost {
		return "", nil
	}
	if !found {
		return "", registryCredentialsFault(appRuntime.RegistryCredentialsMissing, "the Docker config.json has no credentials for "+host)
	}
	auth, err := decodeAuthEntry(entry, host)
	if err != nil {
		return "", err
	}
	serialized, err := json.Marshal(auth)
	return base64.URLEncoding.EncodeToString(serialized), err
}

func (c RegistryCredentials) load() (dockerConfigFile, bool, error) {
	var config dockerConfigFile
	directory := strings.TrimSpace(c.ConfigDir)
	if directory == "" {
		return config, false, nil
	}
	encoded, err := os.ReadFile(filepath.Join(directory, "config.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return config, false, nil
	}
	if err != nil {
		return config, false, credentialsInvalid("the Docker config.json cannot be read")
	}
	// A pointer, so that JSON null is refused like any other non-object.
	var decoded *dockerConfigFile
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded == nil {
		return config, false, credentialsInvalid("the Docker config.json is not a valid Docker configuration")
	}
	return *decoded, true, nil
}

func (f dockerConfigFile) delegates(host string) bool {
	if f.CredsStore != "" {
		return true
	}
	for key, helper := range f.CredHelpers {
		if helper != "" && registryHost(key) == host {
			return true
		}
	}
	return false
}

// entry is the auths entry for host; sorted keys keep a config that names a
// registry under several spellings deterministic.
func (f dockerConfigFile) entry(host string) (json.RawMessage, bool) {
	for _, key := range slices.Sorted(maps.Keys(f.Auths)) {
		if registryHost(key) == host {
			return f.Auths[key], true
		}
	}
	return nil, false
}

// decodeAuthEntry sends what Docker clients send: they decode the stored
// base64 "user:password" into the user name and password fields.
func decodeAuthEntry(entry json.RawMessage, host string) (registry.AuthConfig, error) {
	var auth registry.AuthConfig
	invalid := "the Docker config.json credential entry for " + host + " is invalid"
	if err := json.Unmarshal(entry, &auth); err != nil {
		return auth, credentialsInvalid(invalid)
	}
	if auth.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(auth.Auth)
		username, password, ok := strings.Cut(string(decoded), ":")
		if err != nil || !ok || username == "" {
			return auth, credentialsInvalid(invalid)
		}
		auth.Username, auth.Password, auth.Auth = username, password, ""
	}
	if auth.Username == "" && auth.IdentityToken == "" && auth.RegistryToken == "" {
		return auth, credentialsInvalid("the Docker config.json credential entry for " + host + " holds no credentials")
	}
	auth.ServerAddress = host
	return auth, nil
}

// registryHost reduces a Docker config key or an image domain to the host the
// pull talks to, as Docker clients do.
func registryHost(key string) string {
	host := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(key), "https://"), "http://")
	host, _, _ = strings.Cut(host, "/")
	if slices.Contains(dockerHubAliases, host) {
		return dockerHubHost
	}
	return host
}

func credentialsInvalid(detail string) error {
	return registryCredentialsFault(appRuntime.RegistryCredentialsInvalid, detail)
}

// The cause is a fixed phrase plus at most a registry host: never a path,
// file content or a credential.
func registryCredentialsFault(reason, detail string) error {
	return &appRuntime.ProvisioningFault{Reason: reason, Cause: errors.New(detail)}
}
