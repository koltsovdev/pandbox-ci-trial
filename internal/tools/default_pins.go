package tools

import (
	"bytes"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"go.yaml.in/yaml/v3"
)

// The first Default of a fresh installation is prepared from these pinned
// versions and their exact mise lock bytes, so it needs no version lookup.
//
//go:embed defaultpins
var shippedDefaultPinFiles embed.FS

const (
	DefaultPinsSchema = "pandbox.default-tool-pins.v1"

	DefaultPinDefectUnreadable = "pins_unreadable"
	DefaultPinDefectMissing    = "selection_missing"
	DefaultPinDefectDuplicate  = "selection_duplicate"
	DefaultPinDefectInvalid    = "selection_invalid"
	DefaultPinDefectFile       = "file_unreadable"
	DefaultPinDefectLock       = "lock_mismatch"
	DefaultPinDefectPlatform   = "platform_unsupported"

	maxDefaultPinsIndex = 1 << 20
)

// defaultPinBackends names the backend each Default tool resolves to.
var defaultPinBackends = map[string]string{
	"claude":     claudeCodeBackend,
	"codex":      "npm:@openai/codex",
	"github-cli": "aqua:cli/cli",
	"gitlab-cli": "gitlab:gitlab-org/cli",
	"python":     "core:python",
}

var defaultPinPlatforms = map[string]string{"linux/amd64": "linux-amd64", "linux/arm64": "linux-arm64"}

// defaultPinGitLabSource is the public GitLab CLI catalog. Live discovery
// records it, with the release tag, as each release's source identity.
const defaultPinGitLabSource = "https://gitlab.com/api/v4/projects/gitlab-org%2Fcli/releases?per_page=100"

// DefaultPinsError is the one reason the shipped pins cannot be used. A
// defective bundle yields no selections at all, so nothing derived from it
// is ever stored. Tool and Platform are empty when pins.json itself is at
// fault.
type DefaultPinsError struct {
	Tool     string
	Platform string
	Defect   string
	Err      error
}

// Error says in plain words which file or tool of this build is broken and
// what the owner can do; the cause follows for whoever fixes the build.
func (e *DefaultPinsError) Error() string {
	if e.Defect == DefaultPinDefectPlatform {
		return "This Pandbox build has no Default tool pins for " + e.Platform + ". Run Pandbox on linux/amd64 or linux/arm64."
	}
	pin := "the " + componentMetadata(e.Tool, "tools").Name + " pin for " + e.Platform
	files := "defaultpins/" + defaultPinPlatforms[e.Platform] + "/" + e.Tool
	var problem string
	switch {
	case e.Tool == "":
		problem = "defaultpins/pins.json cannot be read"
	case e.Defect == DefaultPinDefectMissing:
		problem = pin + " is missing from defaultpins/pins.json"
	case e.Defect == DefaultPinDefectDuplicate:
		problem = pin + " appears more than once in defaultpins/pins.json"
	case e.Defect == DefaultPinDefectFile:
		problem = "the lock files of " + pin + " (" + files + ") cannot be read"
	case e.Defect == DefaultPinDefectLock:
		problem = "the lock files of " + pin + " (" + files + ") do not belong to it"
	default:
		problem = pin + " in defaultpins/pins.json is invalid"
	}
	message := "This Pandbox build cannot prepare Default: " + problem
	if e.Err != nil {
		message += ": " + strings.TrimSuffix(e.Err.Error(), ".")
	}
	return message + ". Install another Pandbox release."
}

func (e *DefaultPinsError) Unwrap() error { return e.Err }

// PinnedSelection is one Default tool on one platform. It carries only values
// that cannot be derived: recipe and base ABI come from the running Worker.
type PinnedSelection struct {
	Tool              string `json:"tool"`
	Platform          string `json:"platform"`
	Backend           string `json:"backend"`
	Version           string `json:"version"`
	SourceIdentity    string `json:"source_identity"`
	Integrity         string `json:"integrity"`
	SourceURL         string `json:"source_url"`
	InstallerIdentity string `json:"installer_identity"`

	Frozen MiseFrozenInput `json:"-"`
}

// Release is built field by field: ComponentRelease's JSON form omits the
// backend, source identity and integrity that unit keys depend on.
func (s PinnedSelection) Release() ComponentRelease {
	return ComponentRelease{Version: s.Version, Backend: s.Backend, SourceIdentity: s.SourceIdentity, SourceURL: s.SourceURL, Integrity: s.Integrity}
}

// Matches compares the inputs a selection determines. Recipe and base ABI are
// supplied by the running Worker and are not part of the shipped data.
func (s PinnedSelection) Matches(input artifact.ToolInputs) bool {
	return input.Platform == s.Platform && input.Backend == s.Backend && input.Tool == s.Tool &&
		input.Version == s.Version && input.SourceIdentity == s.SourceIdentity && input.Integrity == s.Integrity
}

// DefaultPins holds a validated bundle: one usable selection for every
// Default tool on every supported platform.
type DefaultPins struct {
	tools      []string
	selections map[string]PinnedSelection
}

type defaultPinsIndex struct {
	Schema     string            `json:"schema"`
	Selections []PinnedSelection `json:"selections"`
}

var shippedDefaultPins = sync.OnceValues(func() (DefaultPins, error) {
	root, err := fs.Sub(shippedDefaultPinFiles, "defaultpins")
	if err != nil {
		return DefaultPins{}, &DefaultPinsError{Defect: DefaultPinDefectUnreadable, Err: err}
	}
	return LoadDefaultPins(root)
})

// ShippedDefaultPins returns the pins embedded in this build, validated once.
func ShippedDefaultPins() (DefaultPins, error) { return shippedDefaultPins() }

// LoadDefaultPins validates the whole bundle before returning any selection.
// The first defect is the error, a *DefaultPinsError naming the tool and
// platform when it is tied to one.
func LoadDefaultPins(root fs.FS) (DefaultPins, error) {
	return loadDefaultPins(root, defaultPinTools())
}

func loadDefaultPins(root fs.FS, tools []string) (DefaultPins, error) {
	index, err := readDefaultPinsIndex(root)
	if err != nil {
		return DefaultPins{}, &DefaultPinsError{Defect: DefaultPinDefectUnreadable, Err: err}
	}
	selections := map[string]PinnedSelection{}
	for _, selection := range index.Selections {
		defect := func(code string, err error) (DefaultPins, error) {
			return DefaultPins{}, &DefaultPinsError{Tool: selection.Tool, Platform: selection.Platform, Defect: code, Err: err}
		}
		key := defaultPinKey(selection.Platform, selection.Tool)
		if _, seen := selections[key]; seen {
			return defect(DefaultPinDefectDuplicate, nil)
		}
		if !slices.Contains(tools, selection.Tool) || defaultPinPlatforms[selection.Platform] == "" {
			return defect(DefaultPinDefectInvalid, errors.New("not a Default tool on a supported platform"))
		}
		if err := selection.validateFields(); err != nil {
			return DefaultPins{}, err
		}
		frozen, err := readDefaultPinFiles(root, selection)
		if err != nil {
			return defect(DefaultPinDefectFile, err)
		}
		selection.Frozen = frozen
		if err := selection.validateFrozen(); err != nil {
			return DefaultPins{}, err
		}
		selections[key] = selection
	}
	for _, platform := range slices.Sorted(maps.Keys(defaultPinPlatforms)) {
		for _, tool := range tools {
			if _, ok := selections[defaultPinKey(platform, tool)]; !ok {
				return DefaultPins{}, &DefaultPinsError{Tool: tool, Platform: platform, Defect: DefaultPinDefectMissing}
			}
		}
	}
	return DefaultPins{tools: tools, selections: selections}, nil
}

// Tools returns one selection for every Default tool, sorted by id.
func (p DefaultPins) Tools(platform string) ([]PinnedSelection, error) {
	if p.selections == nil {
		return nil, &DefaultPinsError{Defect: DefaultPinDefectUnreadable, Err: errors.New("the pins were not loaded")}
	}
	if defaultPinPlatforms[platform] == "" {
		return nil, &DefaultPinsError{Platform: platform, Defect: DefaultPinDefectPlatform}
	}
	out := make([]PinnedSelection, 0, len(p.tools))
	for _, tool := range p.tools {
		out = append(out, p.selections[defaultPinKey(platform, tool)])
	}
	return out, nil
}

// ForInputs finds the selection that determined these inputs.
func (p DefaultPins) ForInputs(input artifact.ToolInputs) (PinnedSelection, bool) {
	selection, ok := p.selections[defaultPinKey(input.Platform, input.Tool)]
	return selection, ok && selection.Matches(input)
}

func defaultPinTools() []string {
	tools := make([]string, 0, len(environment.DefaultDefinition().Tools))
	for _, choice := range environment.DefaultDefinition().Tools {
		tools = append(tools, choice.ID)
	}
	sort.Strings(tools)
	return tools
}

func defaultPinKey(platform, tool string) string { return platform + "\x00" + tool }

// ValidateShippedToolInput checks a selection and its frozen input as the
// loader does, so a freeze that uses the shipped bytes in place of mise
// relies on the same checks. The error is a *DefaultPinsError.
func ValidateShippedToolInput(selection PinnedSelection) error {
	if err := selection.validateFields(); err != nil {
		return err
	}
	return selection.validateFrozen()
}

// validateFields accepts only the values live discovery records for the tool
// on its public source, frozen for the mise this build installs with, so a
// shipped selection keys the same unit as the live path.
func (s PinnedSelection) validateFields() error {
	invalid := func(reason string) error {
		return &DefaultPinsError{Tool: s.Tool, Platform: s.Platform, Defect: DefaultPinDefectInvalid, Err: errors.New(reason)}
	}
	if defaultPinPlatforms[s.Platform] == "" || defaultPinBackends[s.Tool] == "" {
		return invalid("not a Default tool on a supported platform")
	}
	for _, value := range []string{s.Version, s.SourceIdentity, s.Integrity, s.SourceURL, s.InstallerIdentity} {
		if strings.ContainsAny(value, "\r\n\"\x00") {
			return invalid("a field holds a control character or quote")
		}
	}
	if s.Version == "" || s.Backend != defaultPinBackends[s.Tool] {
		return invalid("the version is empty or the backend is not " + defaultPinBackends[s.Tool])
	}
	if installer, _ := WorkspaceInstallerIdentity(s.Platform); s.InstallerIdentity != installer {
		return invalid("it was frozen for another mise than this build installs with")
	}
	var source, url string
	var integrity bool
	switch s.Tool {
	case "codex":
		source = "https://registry.npmjs.org/@openai/codex/-/codex-" + s.Version + ".tgz"
		url = source
		integrity = strings.HasPrefix(s.Integrity, "sha512-")
	case "gitlab-cli":
		source = defaultPinGitLabSource + "#v" + s.Version
		url = "https://gitlab.com/gitlab-org/cli/-/releases/v" + s.Version + "/downloads/glab_" + s.Version + "_linux_" + strings.TrimPrefix(s.Platform, "linux/") + ".tar.gz"
		digest, err := hex.DecodeString(s.Integrity)
		integrity = err == nil && len(digest) == 32
	default:
		source = s.Backend + "@" + s.Version
		integrity = s.Integrity == ""
	}
	if s.SourceIdentity != source || s.SourceURL != url || !integrity {
		return invalid("its source is not the one discovery records for " + componentMetadata(s.Tool, "tools").Name)
	}
	return nil
}

// validateFrozen binds the frozen input to the selection: the config the live
// freeze would pass mise, a lock for exactly this tool and version, the
// verified platform archive the live freeze requires, and the catalog
// integrity wherever the selection has one.
func (s PinnedSelection) validateFrozen() error {
	mismatch := func(err error) error {
		return &DefaultPinsError{Tool: s.Tool, Platform: s.Platform, Defect: DefaultPinDefectLock, Err: err}
	}
	tool := environment.Tool{ID: s.Tool, Backend: s.Backend, Version: s.Version}
	config, err := miseToolsConfig([]environment.Tool{tool})
	if err != nil || !bytes.Equal(s.Frozen.Config, config) {
		return mismatch(errors.New("the mise config is not the one this selection freezes with"))
	}
	if len(s.Frozen.BrowserPackage) != 0 || len(s.Frozen.BrowserLock) != 0 {
		return mismatch(errors.New("a tool pin carries browser inputs"))
	}
	if err := bindDefaultPinLocks(s, s.Frozen); err != nil {
		return mismatch(err)
	}
	// The platform table of this selection's lock entry: the archive mise
	// installs on this platform, its checksum and its provenance.
	table := miseLockTable(s.Backend)
	platform, _ := misePlatformKey(s.Platform)
	entry, _ := miseArtifactLockEntry(string(s.Frozen.Lock), table, tool)
	_, archive, found := strings.Cut(entry, "[tools."+table+`."platforms.`+platform+`"]`)
	if next := strings.Index(archive, "\n["); next >= 0 {
		archive = archive[:next]
	}
	url, _ := miseLockString(archive, "url")
	checksum, _ := miseLockString(archive, "checksum")
	provenance, _ := miseLockString(archive, "provenance")
	switch s.Tool {
	case "github-cli":
		// A live freeze accepts a checksum-only gh lock; a shipped one must
		// also carry the release attestation the generator's mise verified.
		if validateMiseGitHubCLIArtifactLock(s.Frozen.Lock, tool, s.Platform) != nil || provenance != "github-attestations" {
			return mismatch(errors.New("mise.lock records no attested GitHub CLI archive for this platform"))
		}
	case "gitlab-cli":
		if !found || misePlatformArtifactIssue(entry, table, platform) != "" || url != s.SourceURL || checksum != "sha256:"+s.Integrity {
			return mismatch(errors.New("mise.lock does not record the GitLab CLI archive and checksum of this selection"))
		}
	case "python":
		// As for gh: the live freeze checks the archive, a shipped Python
		// must also carry the attestation the generator's mise verified.
		if validateMisePythonArtifactLock(s.Frozen.Lock, tool, s.Platform, nil) != nil || provenance != "github-attestations" {
			return mismatch(errors.New("mise.lock records no attested Python archive for this platform"))
		}
	}
	input := artifact.ToolInputs{Platform: s.Platform, Backend: s.Backend, Tool: s.Tool, Version: s.Version, SourceIdentity: s.SourceIdentity, Integrity: s.Integrity}
	if err := verifyUnitNPMPin(input, s.Frozen); err != nil {
		return mismatch(err)
	}
	return nil
}

func readDefaultPinsIndex(root fs.FS) (defaultPinsIndex, error) {
	var index defaultPinsIndex
	if root == nil {
		return index, errors.New("default pins are not embedded")
	}
	raw, err := fs.ReadFile(root, "pins.json")
	if err != nil {
		return index, err
	}
	if len(raw) > maxDefaultPinsIndex {
		return index, errors.New("default pins index exceeds its size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&index); err != nil {
		return index, err
	}
	if decoder.More() || index.Schema != DefaultPinsSchema {
		return index, errors.New("default pins index is not schema " + DefaultPinsSchema)
	}
	return index, nil
}

// Files are found by convention: <platform>/<tool>/mise.lock and
// dependency-locks/<rest>, which is the frozen input key .mise/locks/<rest>.
// The config is not shipped: the live freeze's formatter derives it.
func readDefaultPinFiles(root fs.FS, selection PinnedSelection) (MiseFrozenInput, error) {
	directory := path.Join(defaultPinPlatforms[selection.Platform], selection.Tool)
	config, err := miseToolsConfig([]environment.Tool{{ID: selection.Tool, Backend: selection.Backend, Version: selection.Version}})
	if err != nil {
		return MiseFrozenInput{}, err
	}
	lock, err := fs.ReadFile(root, path.Join(directory, "mise.lock"))
	if err != nil {
		return MiseFrozenInput{}, err
	}
	frozen := MiseFrozenInput{Config: config, Lock: lock}
	locks := path.Join(directory, "dependency-locks")
	total := 0
	err = fs.WalkDir(root, locks, func(name string, entry fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, fs.ErrNotExist) && name == locks {
			return fs.SkipDir
		}
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return errors.New("default pin dependency lock is not a regular file")
		}
		key := ".mise/locks/" + strings.TrimPrefix(name, locks+"/")
		if !validMiseDependencyPath(key) || len(frozen.DependencyLocks) >= maxMiseDependencyLockFiles {
			return errors.New("default pin dependency lock path is invalid")
		}
		contents, err := fs.ReadFile(root, name)
		if err != nil {
			return err
		}
		total += len(contents)
		if len(contents) > maxMiseDependencyLockBytes || total > maxMiseDependencyLocksBytes {
			return errors.New("default pin dependency locks exceed their size limit")
		}
		if frozen.DependencyLocks == nil {
			frozen.DependencyLocks = map[string][]byte{}
		}
		frozen.DependencyLocks[key] = contents
		return nil
	})
	return frozen, err
}

// bindDefaultPinLocks rejects lock bytes that are self-consistent but belong
// to another tool or version: the lockfile holds exactly this backend at this
// version, and an npm tool's dependency lock declares exactly this package at
// this version, with the catalog integrity when the selection has one.
func bindDefaultPinLocks(selection PinnedSelection, frozen MiseFrozenInput) error {
	tool := environment.Tool{ID: selection.Tool, Backend: selection.Backend, Version: selection.Version}
	if strings.Count(string(frozen.Lock), "[[tools.") != 1 {
		return errors.New("mise.lock does not hold exactly one tool")
	}
	if _, found := miseArtifactLockEntry(string(frozen.Lock), miseLockTable(selection.Backend), tool); !found {
		return errors.New("mise.lock holds another tool or version")
	}
	if err := validateMiseDependencyLocks(frozen); err != nil {
		return err
	}
	name, npm := strings.CutPrefix(selection.Backend, "npm:")
	if !npm {
		if len(frozen.DependencyLocks) != 0 {
			return errors.New("only npm tools ship dependency locks")
		}
		return nil
	}
	files := map[string]int{}
	for key := range frozen.DependencyLocks {
		files[path.Base(key)]++
	}
	if len(frozen.DependencyLocks) != 2 || files["package.json"] != 1 || files["aube-lock.yaml"] != 1 {
		return fmt.Errorf("an npm tool's dependency-locks must hold exactly one package.json and one aube-lock.yaml, and these hold %d package.json, %d aube-lock.yaml and %d other files",
			files["package.json"], files["aube-lock.yaml"], len(frozen.DependencyLocks)-files["package.json"]-files["aube-lock.yaml"])
	}
	for key, contents := range frozen.DependencyLocks {
		switch path.Base(key) {
		case "package.json":
			var manifest struct {
				Dependencies map[string]string `json:"dependencies"`
			}
			if json.Unmarshal(contents, &manifest) != nil || len(manifest.Dependencies) != 1 || manifest.Dependencies[name] != selection.Version {
				return errors.New("package.json declares another package or version")
			}
		case "aube-lock.yaml":
			var lock struct {
				Importers map[string]struct {
					Dependencies map[string]struct{ Specifier, Version string }
				}
				Packages map[string]struct {
					Resolution struct{ Integrity string }
				}
			}
			if yaml.Unmarshal(contents, &lock) != nil {
				return errors.New("aube-lock.yaml cannot be read")
			}
			root := lock.Importers["."]
			dependency, declared := root.Dependencies[name]
			if len(lock.Importers) != 1 || len(root.Dependencies) != 1 || !declared || dependency.Specifier != selection.Version || dependency.Version != selection.Version {
				return errors.New("aube-lock.yaml installs another package or version")
			}
			if resolved, ok := lock.Packages[name+"@"+selection.Version]; !ok || selection.Integrity != "" && resolved.Resolution.Integrity != selection.Integrity {
				return errors.New("aube-lock.yaml does not resolve the selected package integrity")
			}
		}
	}
	return nil
}

// miseLockTable is a backend's table name in mise.lock: mise writes a core
// plugin under its short name ([[tools.python]]) and any other backend
// quoted ([[tools."aqua:cli/cli"]]).
func miseLockTable(backend string) string {
	if name, core := strings.CutPrefix(backend, "core:"); core {
		return name
	}
	return strconv.Quote(backend)
}

// DefaultPinTools lists the Default tool ids the pins cover, sorted.
func DefaultPinTools() []string { return slices.Clone(defaultPinTools()) }
