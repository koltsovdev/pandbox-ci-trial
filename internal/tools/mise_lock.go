package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/koltsovdev/pandbox/internal/environment"
)

type MiseLockBundle struct {
	Lock  []byte
	Files map[string][]byte
	// Diagnostics is mise's debug log of a Python lock: why mise skipped the
	// platform is recorded only there.
	Diagnostics []byte
}

// misePlatformKey is mise's name for a target platform, as used by its lock
// command, its lockfile tables and its log.
func misePlatformKey(platform string) (string, bool) {
	key, ok := map[string]string{"linux/amd64": "linux-x64", "linux/arm64": "linux-arm64"}[platform]
	return key, ok
}

// Lock consumes only a generated config in a private directory. Both the
// lockfile and its referenced package locks become frozen build input.
func (m LocalMiseCommand) Lock(ctx context.Context, config []byte, platform string) (MiseLockBundle, error) {
	misePlatform, ok := misePlatformKey(platform)
	if !ok {
		return MiseLockBundle{}, errors.New("unsupported mise lock platform")
	}
	backend := ""
	if bytes.Contains(config, []byte(`core:python`)) {
		backend = "core:python"
	}
	_, bundle, err := m.run(ctx, miseInvocation{Config: config, Stage: "lock", Backend: backend, Arguments: []string{"--no-hooks", "lock", "--platform", misePlatform},
		Diagnostics: backend == "core:python"})
	return bundle, err
}

type MiseFrozenInput struct {
	Config          []byte            `json:"config"`
	Lock            []byte            `json:"lock"`
	DependencyLocks map[string][]byte `json:"dependency_locks,omitempty"`
	BrowserPackage  []byte            `json:"browser_package,omitempty"`
	BrowserLock     []byte            `json:"browser_lock,omitempty"`
}

// Limits of a frozen input's dependency locks, whether mise wrote them or
// they ship as Default pins.
const (
	maxMiseDependencyLockFiles  = 128
	maxMiseDependencyLockBytes  = 2 << 20
	maxMiseDependencyLocksBytes = 8 << 20
)

var aubeLockReference = regexp.MustCompile(`aube = \{ path = "([^"]+)", digest = "sha256:([0-9a-f]{64})" \}`)

func validMiseDependencyPath(name string) bool {
	return name == path.Clean(name) && strings.HasPrefix(name, ".mise/locks/") && !strings.Contains(name, "..") && !strings.Contains(name, "\\")
}

func readMiseDependencyLocks(directory string) (map[string][]byte, error) {
	root := filepath.Join(directory, ".mise", "locks")
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	total := int64(0)
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return errors.New("mise dependency lock is not a regular file")
		}
		relative, err := filepath.Rel(directory, name)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if !validMiseDependencyPath(relative) || len(files) >= maxMiseDependencyLockFiles {
			return errors.New("mise dependency lock path is invalid")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if info.Size() > maxMiseDependencyLockBytes || total > maxMiseDependencyLocksBytes {
			return errors.New("mise dependency locks exceed size limit")
		}
		contents, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		files[relative] = contents
		return nil
	})
	return files, err
}

func validateMiseDependencyLocks(input MiseFrozenInput) error {
	if len(input.Lock) > 4<<20 {
		return errors.New("mise lockfile exceeds size limit")
	}
	references := aubeLockReference.FindAllSubmatch(input.Lock, -1)
	if bytes.Contains(input.Lock, []byte("aube =")) && len(references) == 0 {
		return errors.New("mise dependency lock reference is malformed")
	}
	expected := map[string]bool{}
	for _, reference := range references {
		base := string(reference[1])
		if !validMiseDependencyPath(base + "/aube-lock.yaml") {
			return errors.New("mise dependency lock reference is invalid")
		}
		for _, name := range []string{base + "/package.json", base + "/aube-lock.yaml"} {
			if len(input.DependencyLocks[name]) == 0 {
				return fmt.Errorf("frozen mise dependency lock is missing: %s", name)
			}
			expected[name] = true
		}
		digest := sha256.Sum256(input.DependencyLocks[base+"/aube-lock.yaml"])
		if hex.EncodeToString(digest[:]) != string(reference[2]) {
			return errors.New("frozen mise dependency lock digest mismatch")
		}
	}
	if len(expected) != len(input.DependencyLocks) {
		return errors.New("frozen mise dependency lock set does not match mise.lock")
	}
	return nil
}

// miseToolsConfig is the config a frozen input carries for selections sorted
// by id. Shipped Default pins derive theirs with it instead of shipping it.
func miseToolsConfig(ordered []environment.Tool) ([]byte, error) {
	var config strings.Builder
	config.WriteString("[tools]\n")
	for _, selection := range ordered {
		if selection.Backend == "" || selection.Version == "" || strings.ContainsAny(selection.Backend, "\r\n\"") || strings.ContainsAny(selection.Version, "\r\n\"") {
			return nil, fmt.Errorf("invalid frozen mise selection %q", selection.ID)
		}
		fmt.Fprintf(&config, "%q = %q\n", selection.Backend, selection.Version)
	}
	return []byte(config.String()), nil
}

// FreezeInput is the only installation-specific boundary used by profile
// resolution. The profile itself contains exact upstream strings at this point.
func (m MiseAdapter) FreezeInput(ctx context.Context, selections []environment.Tool, platform string) (MiseFrozenInput, error) {
	if len(selections) == 0 {
		if platform != "linux/amd64" && platform != "linux/arm64" {
			return MiseFrozenInput{}, errors.New("unsupported mise lock platform")
		}
		// mise lock succeeds without creating a file when there are no tools.
		// Service-only and browser-only profiles still need immutable build input.
		return MiseFrozenInput{Config: []byte("[tools]\n"), Lock: []byte("lockfile_version = 3\n")}, nil
	}
	locker, ok := m.Command.(interface {
		Lock(context.Context, []byte, string) (MiseLockBundle, error)
	})
	if !ok {
		return MiseFrozenInput{}, errors.New("mise command cannot freeze lock inputs")
	}
	ordered := append([]environment.Tool(nil), selections...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	config, err := miseToolsConfig(ordered)
	if err != nil {
		return MiseFrozenInput{}, err
	}
	bundle, err := locker.Lock(ctx, config, platform)
	if err != nil {
		return MiseFrozenInput{}, err
	}
	if len(bundle.Lock) == 0 {
		return MiseFrozenInput{}, errors.New("mise returned an empty lockfile")
	}
	input := MiseFrozenInput{Config: config, Lock: bundle.Lock, DependencyLocks: bundle.Files}
	for _, selection := range ordered {
		if selection.ID == "python" && selection.Backend == "core:python" {
			if err := validateMisePythonArtifactLock(input.Lock, selection, platform, bundle.Diagnostics); err != nil {
				return MiseFrozenInput{}, err
			}
		}
		// mise can report a successful lock with only provenance metadata
		// when an Aqua GitHub release lookup fails.
		if selection.Backend == "aqua:cli/cli" {
			if err := validateMiseGitHubCLIArtifactLock(input.Lock, selection, platform); err != nil {
				return MiseFrozenInput{}, err
			}
		}
	}
	if err := validateMiseDependencyLocks(input); err != nil {
		return MiseFrozenInput{}, err
	}
	return input, nil
}

// Collect the lock bundle before the invocation releases its private workspace.
func (w *miseWorkspace) frozenResult(invocation miseInvocation) (MiseLockBundle, error) {
	locked, err := os.ReadFile(filepath.Join(w.directory, "mise.lock"))
	if err != nil {
		return MiseLockBundle{}, invalidMiseResponse(invocation.Stage, invocation.Backend, err)
	}
	files, err := readMiseDependencyLocks(w.directory)
	if err != nil {
		return MiseLockBundle{}, invalidMiseResponse(invocation.Stage, invocation.Backend, err)
	}
	return MiseLockBundle{Lock: locked, Files: files}, nil
}
