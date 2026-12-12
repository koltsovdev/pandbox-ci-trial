package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

const ToolUnitRoot = "/opt/pandbox/environment/units"

const (
	ToolUnitVolumeLabel  = "io.pandbox.tool-unit"
	ToolUnitAttemptLabel = "io.pandbox.tool-unit-attempt"
	ToolUnitManifestFile = "complete.json"
	ToolUnitVolumeRole   = "tool-installation"
)

var (
	unitDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	unitNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	unitVolumePattern = regexp.MustCompile(`^pandbox-[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	unitEnvName       = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
)

// ToolInputs identifies one acquisition and installation request. Catalog
// refresh timestamps and profile properties never enter this identity.
type ToolInputs struct {
	Platform       string `bson:"platform" json:"platform"`
	Backend        string `bson:"backend" json:"backend"`
	Tool           string `bson:"tool" json:"tool"`
	Version        string `bson:"version" json:"version"`
	SourceIdentity string `bson:"source_identity" json:"source_identity"`
	Integrity      string `bson:"integrity,omitempty" json:"integrity,omitempty"`
	Recipe         string `bson:"recipe" json:"recipe"`
	BaseABI        string `bson:"base_abi" json:"base_abi"`
}

func (i ToolInputs) QueueKey() string { return unitDigest(i) }

// InstalledKey includes the frozen bytes' complete dependency lock. A base
// image rebuild within the same ABI keeps the installed unit.
func (i ToolInputs) InstalledKey(frozenDigest string) string {
	return unitDigest([2]string{i.QueueKey(), frozenDigest})
}

// ToolUnitVerification selects probes independently from installation.
type ToolUnitVerification struct {
	Base    LocalImage `bson:"base" json:"base"`
	Runtime string     `bson:"runtime" json:"runtime"`
	Policy  string     `bson:"policy" json:"policy"`
}

func (v ToolUnitVerification) Key(installKey string) string {
	return unitDigest(struct {
		Install string
		Policy  ToolUnitVerification
	}{installKey, v})
}

// ToolExports is the verified part of the unit manifest. BinDirectories are
// relative to the unit root. Environment and Executables have exclusive
// ownership within a composition.
type ToolExports struct {
	BinDirectories []string          `bson:"bin_directories" json:"bin_directories"`
	Executables    []string          `bson:"executables" json:"executables"`
	Environment    map[string]string `bson:"environment,omitempty" json:"environment,omitempty"`
}

func (e ToolExports) Validate(root string) error {
	seen := make(map[string]bool, len(e.BinDirectories))
	for _, dir := range e.BinDirectories {
		if !validUnitDirectory(dir) || seen[dir] {
			return fmt.Errorf("invalid or duplicate bin directory in tool unit %s", root)
		}
		seen[dir] = true
	}
	clear(seen)
	for _, name := range e.Executables {
		if !unitNamePattern.MatchString(name) || seen[name] {
			return fmt.Errorf("invalid or duplicate executable in tool unit %s", root)
		}
		seen[name] = true
	}
	for name, value := range e.Environment {
		if !unitEnvName.MatchString(name) || protectedUnitEnvironment(name) ||
			len(value) > 4096 || strings.ContainsAny(value, "\x00\r\n") || strings.Contains(value, "/tmp/") {
			return fmt.Errorf("invalid tool unit environment variable %q", name)
		}
	}
	return nil
}

func validUnitDirectory(value string) bool {
	if value == "" || value == "." || value != path.Clean(value) {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == ".." || !unitNamePattern.MatchString(segment) && segment != ".bin" {
			return false
		}
	}
	return true
}

func protectedUnitEnvironment(name string) bool {
	switch name {
	case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "PWD", "ENV", "BASH_ENV":
		return true
	}
	for _, prefix := range []string{"PANDBOX_", "LD_", "NODE_", "XDG_", "LC_", "CODEX_", "CLAUDE_", "GIT_", "CI_", "MISE_", "NPM_CONFIG_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	for _, private := range []string{"TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "AUTH"} {
		if strings.Contains(name, private) {
			return true
		}
	}
	return false
}

// ToolUnit names a completed physical generation on one Engine. Verification
// can be updated on that generation without changing its mount or manifest.
type ToolUnit struct {
	QueueKey       string      `bson:"queue_key" json:"queue_key"`
	InstallKey     string      `bson:"install_key" json:"install_key"`
	AttemptID      string      `bson:"attempt_id" json:"attempt_id"`
	EngineID       string      `bson:"engine_id" json:"engine_id"`
	Volume         string      `bson:"volume" json:"volume"`
	ManifestSHA256 string      `bson:"manifest_sha256" json:"manifest_sha256"`
	Verification   string      `bson:"verification" json:"verification"`
	CodexAuthOwner bool        `bson:"codex_auth_owner,omitempty" json:"codex_auth_owner,omitempty"`
	Exports        ToolExports `bson:"exports" json:"exports"`
}

func (u ToolUnit) Root() string { return ToolUnitRoot + "/" + u.InstallKey }

func (u ToolUnit) Validate() error {
	if !unitDigestPattern.MatchString(u.QueueKey) || !unitDigestPattern.MatchString(u.InstallKey) ||
		!unitDigestPattern.MatchString(u.ManifestSHA256) || !unitDigestPattern.MatchString(u.Verification) ||
		!unitNamePattern.MatchString(u.AttemptID) || strings.TrimSpace(u.EngineID) == "" ||
		strings.TrimSpace(u.EngineID) != u.EngineID || !unitVolumePattern.MatchString(u.Volume) {
		return errors.New("tool unit requires an exact physical generation and verification")
	}
	return u.Exports.Validate(u.Root())
}

type ToolMount struct {
	Path           string `json:"path"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

// ToolLaunch is the one launch projection for the process profile and login
// shell. The mount list is kept in the order frozen by admission.
type ToolLaunch struct {
	Mounts      []ToolMount       `json:"mounts"`
	Path        []string          `json:"path"`
	Environment map[string]string `json:"environment"`
}

func ComposeToolLaunch(units []ToolUnit) (ToolLaunch, error) {
	result := ToolLaunch{Mounts: []ToolMount{}, Path: []string{}, Environment: map[string]string{}}
	mounts := make(map[string]bool, len(units))
	executables := map[string]string{}
	for _, unit := range units {
		if err := unit.Validate(); err != nil {
			return ToolLaunch{}, err
		}
		root := unit.Root()
		if mounts[root] {
			return ToolLaunch{}, fmt.Errorf("duplicate tool unit %s", unit.InstallKey)
		}
		mounts[root] = true
		result.Mounts = append(result.Mounts, ToolMount{Path: root, ManifestSHA256: unit.ManifestSHA256})
		for _, dir := range unit.Exports.BinDirectories {
			result.Path = append(result.Path, root+"/"+dir)
		}
		for _, name := range unit.Exports.Executables {
			if executables[name] != "" {
				return ToolLaunch{}, fmt.Errorf("selected tools both provide executable %q", name)
			}
			executables[name] = root
		}
		for name, value := range unit.Exports.Environment {
			if _, exists := result.Environment[name]; exists {
				return ToolLaunch{}, fmt.Errorf("selected tools both export %q", name)
			}
			result.Environment[name] = value
		}
	}
	return result, nil
}

// SameToolGeneration is independent of the runtime and probe receipt.
func (u ToolUnit) SameToolGeneration(other ToolUnit) bool {
	return u.QueueKey == other.QueueKey && u.InstallKey == other.InstallKey &&
		u.AttemptID == other.AttemptID && u.EngineID == other.EngineID &&
		u.Volume == other.Volume && u.ManifestSHA256 == other.ManifestSHA256
}

func (u ToolUnit) Clone() ToolUnit {
	u.Exports.BinDirectories = slices.Clone(u.Exports.BinDirectories)
	u.Exports.Executables = slices.Clone(u.Exports.Executables)
	if u.Exports.Environment != nil {
		env := make(map[string]string, len(u.Exports.Environment))
		for name, value := range u.Exports.Environment {
			env[name] = value
		}
		u.Exports.Environment = env
	}
	return u
}

func unitDigest(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err) // All callers pass fixed structs containing only strings.
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}
