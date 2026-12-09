package tools

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	referencepkg "github.com/distribution/reference"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const localBuildInputsFile = "pandbox-build-inputs.json"

var localInputRepository = regexp.MustCompile(`^127\.0\.0\.1:([0-9]{1,5})/[a-z0-9][a-z0-9._/-]*$`)
var localInputIdentity = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var localBuilderName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,100}$`)

type localBuildInputs struct {
	Schema                int               `json:"schema"`
	EngineID              string            `json:"engine_id"`
	Platform              string            `json:"platform"`
	Builder               string            `json:"builder"`
	BuilderNode           string            `json:"builder_node"`
	BuilderContainerID    string            `json:"builder_container_id"`
	RegistryContainerID   string            `json:"registry_container_id"`
	RegistryContainerName string            `json:"registry_container_name"`
	RegistryMemoryBytes   int64             `json:"registry_memory_bytes"`
	RegistryPidsLimit     int64             `json:"registry_pids_limit"`
	CgroupParent          string            `json:"cgroup_parent"`
	Repository            string            `json:"repository"`
	ResourceLabels        map[string]string `json:"resource_labels"`
	BuilderLabels         map[string]string `json:"builder_labels"`
	DriverOptions         map[string]string `json:"driver_options"`
	BuildkitConfigSHA256  string            `json:"buildkit_config_sha256"`
	InputIDs              []string          `json:"input_ids"`
}

func (b BuildxBuilder) localInputTransport() (*localBuildInputs, error) {
	root := os.Getenv("DOCKER_CONFIG")
	if root == "" {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Join(root, localBuildInputsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read local build input binding: %w", err)
	}
	if b.ManagedBuilder && b.ImageLabels["io.pandbox.resource.managed"] != "true" {
		return nil, errors.New("installation-managed BuildKit cannot use a CI transport binding")
	}
	var binding localBuildInputs
	if len(data) > 1<<20 || json.Unmarshal(data, &binding) != nil || binding.Schema != 1 || binding.EngineID == "" || (binding.Platform != "linux/amd64" && binding.Platform != "linux/arm64") || !localBuilderName.MatchString(binding.Builder) || !localBuilderName.MatchString(binding.BuilderNode) || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(binding.BuilderContainerID) || binding.CgroupParent == "" || binding.RegistryMemoryBytes <= 0 || binding.RegistryPidsLimit <= 0 {
		return nil, errors.New("invalid explicit local build input binding")
	}
	parts := localInputRepository.FindStringSubmatch(binding.Repository)
	if len(parts) != 2 || len(binding.ResourceLabels) == 0 || len(binding.ResourceLabels) != len(b.ImageLabels) {
		return nil, errors.New("local build registry lacks exact resource ownership")
	}
	named, nameErr := referencepkg.ParseNormalizedNamed(binding.Repository)
	if nameErr != nil || named.String() != binding.Repository || !referencepkg.IsNameOnly(named) {
		return nil, errors.New("invalid explicit local registry repository")
	}
	for key, value := range b.ImageLabels {
		if value == "" || binding.ResourceLabels[key] != value {
			return nil, errors.New("local build registry has another workload owner")
		}
	}
	port, portErr := strconv.Atoi(parts[1])
	if portErr != nil || port < 1 || port > 65535 || strconv.Itoa(port) != parts[1] || !localBuilderName.MatchString(binding.RegistryContainerName) || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(binding.RegistryContainerID) {
		return nil, errors.New("local build registry identity or port is invalid")
	}
	config, configErr := os.ReadFile(filepath.Join(root, "pandbox-owned-buildkit.toml"))
	if configErr != nil || len(config) > 1<<20 || fmt.Sprintf("%x", sha256.Sum256(config)) != binding.BuildkitConfigSHA256 || binding.DriverOptions["network"] != "host" || binding.DriverOptions["cgroup-parent"] != binding.CgroupParent {
		return nil, errors.New("explicit builder driver/config binding is invalid")
	}
	for key, value := range binding.DriverOptions {
		switch key {
		case "network", "cgroup-parent", "memory", "memory-swap", "cpu-period", "cpu-quota", "cpu-shares", "cpuset-cpus", "cpuset-mems":
		default:
			return nil, errors.New("unsupported explicit builder driver option")
		}
		if value == "" || strings.ContainsAny(value, "\x00\r\n") {
			return nil, errors.New("invalid explicit builder driver option")
		}
	}
	for _, id := range binding.InputIDs {
		if !localInputIdentity.MatchString(id) {
			return nil, errors.New("local build input is not a frozen Engine identity")
		}
	}
	return &binding, nil
}
