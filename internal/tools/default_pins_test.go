package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

// The fixture is a complete bundle written by cmd/pandbox-default-pins with
// the pinned mise and the public providers, at fixed versions:
//
//	generate -out internal/tools/testdata/defaultpins -version claude=2.1.337 \
//	  -version codex=0.174.0 -version github-cli=2.106.1 -version gitlab-cli=1.135.0 \
//	  -version python=3.15.2
//
// Its Codex and GitHub CLI bytes equal those measured before the generator
// existed. The shipped bundle moves with releases; tests use this one.
var pinFixtureTools = defaultPinTools()

func loadPinFixture(t *testing.T) DefaultPins {
	t.Helper()
	pins, err := LoadDefaultPins(os.DirFS("testdata/defaultpins"))
	if err != nil {
		t.Fatal(err)
	}
	return pins
}

func pinTools(t *testing.T, pins DefaultPins, platform string) []PinnedSelection {
	t.Helper()
	selections, err := pins.Tools(platform)
	if err != nil {
		t.Fatal(err)
	}
	return selections
}

func TestDefaultPinsLoadOneSelectionPerToolWithRealLockBytes(t *testing.T) {
	pins := loadPinFixture(t)
	digests := map[string]string{
		"linux/amd64 claude":     "eebb99b61b3c38423d6e2d5e0c956070fa92f278c4c5647c85803131d6ef3994",
		"linux/arm64 claude":     "eebb99b61b3c38423d6e2d5e0c956070fa92f278c4c5647c85803131d6ef3994",
		"linux/amd64 codex":      "40fd572c09d07d8e6b5ee39ddb9611366588b0a2b00a8e4427a9b91b296697bd",
		"linux/arm64 codex":      "40fd572c09d07d8e6b5ee39ddb9611366588b0a2b00a8e4427a9b91b296697bd",
		"linux/amd64 github-cli": "28a7bf38b3ab73b47a159da18bb3fc6177d914d334e9814afa209a6b1082bfa0",
		"linux/arm64 github-cli": "dca578f11fef1f3dc1ad818eae6bfaf27d03533f9103b502774205d3a45374df",
		"linux/amd64 gitlab-cli": "8e7703dea396453bbd3efc44d9038f42cc5077125c92f14f06ae3e98bf1ded5e",
		"linux/arm64 gitlab-cli": "a9bde5f1e3c522d43d5fc080e1170c147642074e62b3aa93419c96a49bf568a9",
		"linux/amd64 python":     "99216cf6c78c78193f907c78a4ab50fb51473f0dba300c2e06c2c0272349eeec",
		"linux/arm64 python":     "0ef2b18ab907f5cf33f9f70f392f8d5730343552f56c01afaa0e00bda270f263",
	}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		selections := pinTools(t, pins, platform)
		ids := make([]string, 0, len(selections))
		for _, selection := range selections {
			ids = append(ids, selection.Tool)
			if selection.Platform != platform || selection.Backend != defaultPinBackends[selection.Tool] {
				t.Fatalf("selection %s/%s has platform %q backend %q", platform, selection.Tool, selection.Platform, selection.Backend)
			}
		}
		if !slices.Equal(ids, pinFixtureTools) {
			t.Fatalf("%s tools = %v", platform, ids)
		}
		for _, selection := range selections {
			want := digests[platform+" "+selection.Tool]
			if got := selection.FrozenDigest(); got != want {
				t.Fatalf("%s/%s frozen digest %s, want the measured %s", platform, selection.Tool, got, want)
			}
			tool := environment.Tool{ID: selection.Tool, Backend: selection.Backend, Version: selection.Version}
			if selection.Backend == "aqua:cli/cli" {
				if err := validateMiseGitHubCLIArtifactLock(selection.Frozen.Lock, tool, platform); err != nil {
					t.Fatalf("%s gh lock: %v", platform, err)
				}
			}
			if err := validateMiseDependencyLocks(selection.Frozen); err != nil {
				t.Fatalf("%s/%s dependency locks: %v", platform, selection.Tool, err)
			}
			input := artifact.ToolInputs{Platform: platform, Backend: selection.Backend, Tool: selection.Tool, Version: selection.Version,
				SourceIdentity: selection.SourceIdentity, Integrity: selection.Integrity}
			if err := verifyUnitNPMPin(input, selection.Frozen); err != nil {
				t.Fatalf("%s/%s npm pin: %v", platform, selection.Tool, err)
			}
		}
	}
}

// Unit keys use the backend, source identity and integrity, which the JSON
// form of ComponentRelease drops; Release keeps them, so the job built from
// a selection is the one its frozen bytes belong to.
func TestDefaultPinsReleaseBuildsTheJobTheSelectionMatches(t *testing.T) {
	pins := loadPinFixture(t)
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		base := prefetchTestBase
		base.Base.Platform = platform
		definition := environment.Definition{Services: []environment.ServiceChoice{}}
		catalogs := map[string]ComponentCatalog{}
		for _, selection := range pinTools(t, pins, platform) {
			definition.Tools = append(definition.Tools, environment.ToolChoice{ID: selection.Tool,
				Selector: environment.Selector{Kind: environment.SelectExact, Version: selection.Version}})
			catalogs["tools:"+selection.Tool] = ComponentCatalog{Releases: []ComponentRelease{selection.Release()}}
			encoded, _ := json.Marshal(selection.Release())
			var lost ComponentRelease
			_ = json.Unmarshal(encoded, &lost)
			if lost.Backend != "" || lost.SourceIdentity != "" {
				t.Fatal("ComponentRelease JSON now keeps key fields; revisit the loader's field-by-field Release")
			}
		}
		_, jobs, err := resolveToolComposition(definition, catalogs, unitProfileBase{Verification: base, ABI: "abi"}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) != len(pinFixtureTools) {
			t.Fatalf("%s jobs = %d", platform, len(jobs))
		}
		for _, job := range jobs {
			selection, ok := pins.ForInputs(job.Input)
			if !ok || selection.Tool != job.Input.Tool {
				t.Fatalf("%s job %+v does not find its selection", platform, job.Input)
			}
			changed := job.Input
			changed.Version += ".1"
			if _, ok := pins.ForInputs(changed); ok {
				t.Fatalf("%s inputs of another version matched %s", platform, job.Input.Tool)
			}
		}
	}
}

// A defective bundle is one named error and no selections, so nothing
// derived from it can be stored and outlive a corrected build.
func TestDefaultPinsRejectADefectiveBundleWithOneNamedError(t *testing.T) {
	fixture := func(edit func(fstest.MapFS)) fstest.MapFS {
		files := fstest.MapFS{}
		root := os.DirFS("testdata/defaultpins")
		err := fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			contents, err := fs.ReadFile(root, name)
			files[name] = &fstest.MapFile{Data: contents}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		edit(files)
		return files
	}
	editIndex := func(edit func(*defaultPinsIndex)) func(fstest.MapFS) {
		return func(files fstest.MapFS) {
			var index defaultPinsIndex
			if err := json.Unmarshal(files["pins.json"].Data, &index); err != nil {
				t.Fatal(err)
			}
			edit(&index)
			files["pins.json"].Data, _ = json.Marshal(index)
		}
	}
	editPin := func(platform, tool string, edit func(*PinnedSelection)) func(fstest.MapFS) {
		return editIndex(func(index *defaultPinsIndex) {
			for i := range index.Selections {
				if index.Selections[i].Platform == platform && index.Selections[i].Tool == tool {
					edit(&index.Selections[i])
					return
				}
			}
			t.Fatalf("the fixture has no %s pin for %s", tool, platform)
		})
	}
	pin := func(files fstest.MapFS, platform, tool string) PinnedSelection {
		var index defaultPinsIndex
		_ = json.Unmarshal(files["pins.json"].Data, &index)
		for _, selection := range index.Selections {
			if selection.Platform == platform && selection.Tool == tool {
				return selection
			}
		}
		t.Fatalf("the fixture has no %s pin for %s", tool, platform)
		return PinnedSelection{}
	}
	if _, err := loadDefaultPins(fixture(func(fstest.MapFS) {}), pinFixtureTools); err != nil {
		t.Fatalf("intact fixture: %v", err)
	}
	for _, tc := range []struct {
		name, tool, platform, defect, message string
		edit                                  func(fstest.MapFS)
	}{
		// One negative control per independent class: a missing selection,
		// the installer identity, GitHub CLI and Python provenance, the GitLab CLI
		// checksum against the integrity, and the npm pin.
		{name: "a Default tool is not shipped", edit: editIndex(func(index *defaultPinsIndex) {
			index.Selections = slices.DeleteFunc(index.Selections, func(s PinnedSelection) bool { return s.Tool == "claude" && s.Platform == "linux/amd64" })
		}), tool: "claude", platform: "linux/amd64", defect: DefaultPinDefectMissing,
			message: "This Pandbox build cannot prepare Default: the Claude Code pin for linux/amd64 is missing from defaultpins/pins.json. Install another Pandbox release."},
		{name: "frozen for another mise", edit: editPin("linux/arm64", "github-cli", func(s *PinnedSelection) {
			s.InstallerIdentity, _ = WorkspaceInstallerIdentity("linux/amd64")
		}), tool: "github-cli", platform: "linux/arm64", defect: DefaultPinDefectInvalid,
			message: "This Pandbox build cannot prepare Default: the GitHub CLI pin for linux/arm64 in defaultpins/pins.json is invalid: it was frozen for another mise than this build installs with. Install another Pandbox release."},
		{name: "GitHub CLI lock without the platform archive", edit: func(files fstest.MapFS) {
			lock := files["linux-amd64/github-cli/mise.lock"].Data
			cut := bytes.Index(lock, []byte("\n[tools.\"aqua:cli/cli\".\"platforms.linux-x64\"]"))
			if cut < 0 {
				t.Fatal("the gh fixture lock has no linux-x64 archive table")
			}
			files["linux-amd64/github-cli/mise.lock"] = &fstest.MapFile{Data: append(slices.Clone(lock[:cut]), '\n')}
		}, tool: "github-cli", platform: "linux/amd64", defect: DefaultPinDefectLock,
			message: "This Pandbox build cannot prepare Default: the lock files of the GitHub CLI pin for linux/amd64 (defaultpins/linux-amd64/github-cli) do not belong to it: mise.lock records no attested GitHub CLI archive for this platform. Install another Pandbox release."},
		{name: "GitHub CLI archive without its attestation", edit: func(files fstest.MapFS) {
			lock := files["linux-arm64/github-cli/mise.lock"].Data
			if bytes.Count(lock, []byte("\nprovenance = \"github-attestations\"\n")) != 1 {
				t.Fatal("the gh fixture lock does not record one attestation")
			}
			files["linux-arm64/github-cli/mise.lock"] = &fstest.MapFile{Data: bytes.Replace(lock, []byte("provenance = \"github-attestations\"\n"), nil, 1)}
		}, tool: "github-cli", platform: "linux/arm64", defect: DefaultPinDefectLock,
			message: "This Pandbox build cannot prepare Default: the lock files of the GitHub CLI pin for linux/arm64 (defaultpins/linux-arm64/github-cli) do not belong to it: mise.lock records no attested GitHub CLI archive for this platform. Install another Pandbox release."},
		{name: "Python archive without its attestation", edit: func(files fstest.MapFS) {
			lock := files["linux-amd64/python/mise.lock"].Data
			if bytes.Count(lock, []byte("\nprovenance = \"github-attestations\"\n")) != 1 {
				t.Fatal("the Python fixture lock does not record one attestation")
			}
			files["linux-amd64/python/mise.lock"] = &fstest.MapFile{Data: bytes.Replace(lock, []byte("provenance = \"github-attestations\"\n"), nil, 1)}
		}, tool: "python", platform: "linux/amd64", defect: DefaultPinDefectLock,
			message: "This Pandbox build cannot prepare Default: the lock files of the Python pin for linux/amd64 (defaultpins/linux-amd64/python) do not belong to it: mise.lock records no attested Python archive for this platform. Install another Pandbox release."},
		{name: "Python archive of the other platform", edit: func(files fstest.MapFS) {
			files["linux-arm64/python/mise.lock"] = files["linux-amd64/python/mise.lock"]
		}, tool: "python", platform: "linux/arm64", defect: DefaultPinDefectLock,
			message: "This Pandbox build cannot prepare Default: the lock files of the Python pin for linux/arm64 (defaultpins/linux-arm64/python) do not belong to it: mise.lock records no attested Python archive for this platform. Install another Pandbox release."},
		{name: "Python under a quoted table mise does not write", edit: func(files fstest.MapFS) {
			files["linux-arm64/python/mise.lock"] = &fstest.MapFile{Data: bytes.ReplaceAll(files["linux-arm64/python/mise.lock"].Data, []byte("tools.python"), []byte(`tools."core:python"`))}
		}, tool: "python", platform: "linux/arm64", defect: DefaultPinDefectLock,
			message: "This Pandbox build cannot prepare Default: the lock files of the Python pin for linux/arm64 (defaultpins/linux-arm64/python) do not belong to it: mise.lock holds another tool or version. Install another Pandbox release."},
		{name: "GitLab CLI checksum is not the catalog integrity", edit: func(files fstest.MapFS) {
			own, other := pin(files, "linux/arm64", "gitlab-cli").Integrity, pin(files, "linux/amd64", "gitlab-cli").Integrity
			files["linux-arm64/gitlab-cli/mise.lock"] = &fstest.MapFile{Data: bytes.Replace(files["linux-arm64/gitlab-cli/mise.lock"].Data, []byte(own), []byte(other), 1)}
		}, tool: "gitlab-cli", platform: "linux/arm64", defect: DefaultPinDefectLock,
			message: "This Pandbox build cannot prepare Default: the lock files of the GitLab CLI pin for linux/arm64 (defaultpins/linux-arm64/gitlab-cli) do not belong to it: mise.lock does not record the GitLab CLI archive and checksum of this selection. Install another Pandbox release."},
		{name: "npm lock of another package integrity", edit: editPin("linux/arm64", "codex", func(s *PinnedSelection) {
			s.Integrity = "sha512-QLkH+KleMFfkEZpVojdhbJkjSKpVi01CHu43KM8aeQ/prbp+6q1184cs061kFRdpSVI94xnKG85+iVfXAj0L8Q=="
		}), tool: "codex", platform: "linux/arm64", defect: DefaultPinDefectLock},

		{name: "unreadable index", edit: func(files fstest.MapFS) { files["pins.json"].Data = []byte("{") },
			defect: DefaultPinDefectUnreadable, message: "This Pandbox build cannot prepare Default: defaultpins/pins.json cannot be read: unexpected EOF. Install another Pandbox release."},
		{name: "unknown index field", edit: func(files fstest.MapFS) {
			files["pins.json"].Data = []byte(`{"schema":"pandbox.default-tool-pins.v1","selections":[],"extra":1}`)
		}, defect: DefaultPinDefectUnreadable},
		{name: "other schema", edit: func(files fstest.MapFS) {
			files["pins.json"].Data = []byte(`{"schema":"pandbox.default-tool-pins.v2","selections":[]}`)
		}, defect: DefaultPinDefectUnreadable},
		{name: "duplicate selection", edit: editIndex(func(index *defaultPinsIndex) {
			index.Selections = append(index.Selections, index.Selections[2])
		}), tool: "github-cli", platform: "linux/amd64", defect: DefaultPinDefectDuplicate},
		{name: "foreign backend", edit: editPin("linux/amd64", "github-cli", func(s *PinnedSelection) { s.Backend = "github:cli/cli" }),
			tool: "github-cli", platform: "linux/amd64", defect: DefaultPinDefectInvalid},
		{name: "empty version", edit: editPin("linux/arm64", "codex", func(s *PinnedSelection) { s.Version = "" }),
			tool: "codex", platform: "linux/arm64", defect: DefaultPinDefectInvalid},
		{name: "not a Default tool", edit: editPin("linux/arm64", "github-cli", func(s *PinnedSelection) { s.Tool = "github" }),
			tool: "github", platform: "linux/arm64", defect: DefaultPinDefectInvalid},
		{name: "unsupported platform", edit: editPin("linux/amd64", "codex", func(s *PinnedSelection) { s.Platform = "linux/s390x" }),
			tool: "codex", platform: "linux/s390x", defect: DefaultPinDefectInvalid},
		{name: "source discovery does not record", edit: editPin("linux/amd64", "github-cli", func(s *PinnedSelection) {
			s.SourceIdentity = "github:cli/cli@2.106.1"
		}), tool: "github-cli", platform: "linux/amd64", defect: DefaultPinDefectInvalid},
		{name: "integrity where discovery records none", edit: editPin("linux/amd64", "claude", func(s *PinnedSelection) {
			s.Integrity = "sha512-QLkH+KleMFfkEZpVojdhbJkjSKpVi01CHu43KM8aeQ/prbp+6q1184cs061kFRdpSVI94xnKG85+iVfXAj0L8Q=="
		}), tool: "claude", platform: "linux/amd64", defect: DefaultPinDefectInvalid},
		{name: "GitLab CLI archive of the other platform", edit: editPin("linux/amd64", "gitlab-cli", func(s *PinnedSelection) {
			s.SourceURL = strings.Replace(s.SourceURL, "_amd64", "_arm64", 1)
		}), tool: "gitlab-cli", platform: "linux/amd64", defect: DefaultPinDefectInvalid},
		{name: "missing lock", edit: func(files fstest.MapFS) { delete(files, "linux-arm64/github-cli/mise.lock") },
			tool: "github-cli", platform: "linux/arm64", defect: DefaultPinDefectFile},
		{name: "dependency lock is a link", edit: func(files fstest.MapFS) {
			files["linux-amd64/codex/dependency-locks/link"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("package.json")}
		}, tool: "codex", platform: "linux/amd64", defect: DefaultPinDefectFile},
		{name: "dependency lock too large", edit: func(files fstest.MapFS) {
			files["linux-arm64/codex/dependency-locks/npm-openai-codex/0.174.0/package.json"].Data = make([]byte, 2<<20+1)
		}, tool: "codex", platform: "linux/arm64", defect: DefaultPinDefectFile},
		// Self-consistent lock bytes of a previous version or a sibling tool,
		// placed under the right directory, are refused.
		{name: "selection of a previous version", edit: editPin("linux/amd64", "codex", func(s *PinnedSelection) {
			s.Version = "0.173.0"
			s.SourceIdentity = "https://registry.npmjs.org/@openai/codex/-/codex-0.173.0.tgz"
			s.SourceURL = s.SourceIdentity
		}), tool: "codex", platform: "linux/amd64", defect: DefaultPinDefectLock,
			message: "This Pandbox build cannot prepare Default: the lock files of the Codex pin for linux/amd64 (defaultpins/linux-amd64/codex) do not belong to it: mise.lock holds another tool or version. Install another Pandbox release."},
		{name: "lock of a sibling tool", edit: func(files fstest.MapFS) {
			files["linux-amd64/codex/mise.lock"] = files["linux-amd64/github-cli/mise.lock"]
			for name := range files {
				if strings.HasPrefix(name, "linux-amd64/codex/dependency-locks/") {
					delete(files, name)
				}
			}
		}, tool: "codex", platform: "linux/amd64", defect: DefaultPinDefectLock},
		{name: "npm tool with a second dependency lock", edit: func(files fstest.MapFS) {
			directory := "linux-amd64/codex/dependency-locks/npm-openai-codex/"
			for _, name := range []string{"package.json", "aube-lock.yaml"} {
				files[directory+"extra/"+name] = &fstest.MapFile{Data: files[directory+"0.174.0/"+name].Data}
			}
			lock := files["linux-amd64/codex/mise.lock"].Data
			start := bytes.Index(lock, []byte("aube = { path = "))
			end := start + bytes.IndexByte(lock[start:], '\n') + 1
			extra := bytes.Replace(lock[start:end], []byte("npm-openai-codex/0.174.0"), []byte("npm-openai-codex/extra"), 1)
			files["linux-amd64/codex/mise.lock"] = &fstest.MapFile{Data: slices.Concat(lock[:end], extra, lock[end:])}
		}, tool: "codex", platform: "linux/amd64", defect: DefaultPinDefectLock,
			message: "This Pandbox build cannot prepare Default: the lock files of the Codex pin for linux/amd64 (defaultpins/linux-amd64/codex) do not belong to it: an npm tool's dependency-locks must hold exactly one package.json and one aube-lock.yaml, and these hold 2 package.json, 2 aube-lock.yaml and 0 other files. Install another Pandbox release."},
		{name: "dependency lock of another version", edit: func(files fstest.MapFS) {
			directory := "linux-amd64/codex/dependency-locks/npm-openai-codex/0.174.0/"
			old := files[directory+"aube-lock.yaml"].Data
			changed := bytes.Replace(old, []byte("        version: 0.174.0"), []byte("        version: 0.173.0"), 1)
			files[directory+"aube-lock.yaml"] = &fstest.MapFile{Data: changed}
			files["linux-amd64/codex/mise.lock"] = &fstest.MapFile{Data: bytes.Replace(files["linux-amd64/codex/mise.lock"].Data,
				[]byte(sha256Hex(old)), []byte(sha256Hex(changed)), 1)}
		}, tool: "codex", platform: "linux/amd64", defect: DefaultPinDefectLock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pins, err := loadDefaultPins(fixture(tc.edit), pinFixtureTools)
			var defect *DefaultPinsError
			if !errors.As(err, &defect) {
				t.Fatalf("error = %v, want a DefaultPinsError", err)
			}
			if defect.Tool != tc.tool || defect.Platform != tc.platform || defect.Defect != tc.defect {
				t.Fatalf("error names %q on %q (%s), want %q on %q (%s)", defect.Tool, defect.Platform, defect.Defect, tc.tool, tc.platform, tc.defect)
			}
			if tc.message != "" && err.Error() != tc.message {
				t.Fatalf("message %q, want %q", err.Error(), tc.message)
			}
			if _, toolsErr := pins.Tools("linux/amd64"); toolsErr == nil {
				t.Fatal("a rejected bundle still returns selections")
			}
		})
	}
	_, err := loadPinFixture(t).Tools("linux/s390x")
	if err == nil || err.Error() != "This Pandbox build has no Default tool pins for linux/s390x. Run Pandbox on linux/amd64 or linux/arm64." {
		t.Fatalf("unsupported platform: %v", err)
	}
}

// A freeze that uses the shipped bytes in place of mise runs the loader's own
// checks on the selection it was handed.
func TestValidateShippedToolInputRunsTheLoaderChecks(t *testing.T) {
	pins := loadPinFixture(t)
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		selections := pinTools(t, pins, platform)
		for _, selection := range selections {
			if err := ValidateShippedToolInput(selection); err != nil {
				t.Fatalf("%s/%s: %v", platform, selection.Tool, err)
			}
		}
		swapped := selections[0]
		swapped.Frozen = selections[1].Frozen
		var defect *DefaultPinsError
		if err := ValidateShippedToolInput(swapped); !errors.As(err, &defect) || defect.Defect != DefaultPinDefectLock || defect.Tool != swapped.Tool {
			t.Fatalf("%s frozen input of %s accepted for %s: %v", platform, selections[1].Tool, swapped.Tool, err)
		}
	}
	var defect *DefaultPinsError
	if err := ValidateShippedToolInput(PinnedSelection{}); !errors.As(err, &defect) || defect.Defect != DefaultPinDefectInvalid {
		t.Fatalf("empty selection: %v", err)
	}
}

// The bundle this build ships is checked offline as a whole, so a defect
// fails the build with its reason: every Default tool on both platforms, one
// version per tool on both, each selection passing the shipped-input checks,
// and each frozen input exactly what the live freeze makes of the same mise
// output. The fixture tests above hold the negative controls.
func TestShippedDefaultPinsAreOneValidBundle(t *testing.T) {
	pins, err := ShippedDefaultPins()
	if err != nil {
		t.Fatal(err)
	}
	if len(defaultPinTools()) != len(environment.DefaultDefinition().Tools) {
		t.Fatalf("pins cover %v", defaultPinTools())
	}
	versions := map[string]string{}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		selections := pinTools(t, pins, platform)
		if len(selections) != len(defaultPinTools()) {
			t.Fatalf("%s ships %d selections", platform, len(selections))
		}
		for _, selection := range selections {
			if err := ValidateShippedToolInput(selection); err != nil {
				t.Fatal(err)
			}
			if version, seen := versions[selection.Tool]; seen && version != selection.Version {
				t.Fatalf("%s ships %s on one platform and %s on the other", selection.Tool, version, selection.Version)
			}
			versions[selection.Tool] = selection.Version
			requireLiveFreezeOf(t, selection)
		}
	}
	root, err := fs.Sub(shippedDefaultPinFiles, "defaultpins")
	if err != nil {
		t.Fatal(err)
	}
	if stray := strayDefaultPinFiles(t, root, pins); len(stray) != 0 {
		t.Fatalf("the shipped bundle embeds files no selection uses: %v", stray)
	}
}

// strayDefaultPinFiles lists the regular files under root that are neither
// pins.json nor a lock file of a validated selection. The loader follows
// pins.json only, so a stale lock or an old tool directory would otherwise be
// embedded unnoticed.
func strayDefaultPinFiles(t *testing.T, root fs.FS, pins DefaultPins) []string {
	t.Helper()
	expected := map[string]bool{"pins.json": true}
	for _, selection := range pins.selections {
		directory := path.Join(defaultPinPlatforms[selection.Platform], selection.Tool)
		expected[path.Join(directory, "mise.lock")] = true
		for key := range selection.Frozen.DependencyLocks {
			expected[path.Join(directory, "dependency-locks", strings.TrimPrefix(key, ".mise/locks/"))] = true
		}
	}
	var stray []string
	err := fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && !expected[name] {
			stray = append(stray, name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return stray
}

func TestStrayDefaultPinFilesAreFound(t *testing.T) {
	pins := loadPinFixture(t)
	files := fstest.MapFS{}
	root := os.DirFS("testdata/defaultpins")
	err := fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		contents, err := fs.ReadFile(root, name)
		files[name] = &fstest.MapFile{Data: contents}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if stray := strayDefaultPinFiles(t, files, pins); len(stray) != 0 {
		t.Fatalf("the fixture has stray files: %v", stray)
	}
	files["linux-amd64/github-cli/old.lock"] = &fstest.MapFile{Data: []byte("stale")}
	files["linux-arm64/go/mise.lock"] = &fstest.MapFile{Data: []byte("stale")}
	if stray := strayDefaultPinFiles(t, files, pins); !slices.Equal(stray, []string{"linux-amd64/github-cli/old.lock", "linux-arm64/go/mise.lock"}) {
		t.Fatalf("stray files found: %v", stray)
	}
}

type capturingMiseLockCommand struct {
	configs *[][]byte
	bundle  MiseLockBundle
}

func (capturingMiseLockCommand) Run(context.Context, []string) ([]byte, error) {
	return nil, errors.New("unexpected mise invocation")
}

func (c capturingMiseLockCommand) Lock(_ context.Context, config []byte, _ string) (MiseLockBundle, error) {
	*c.configs = append(*c.configs, config)
	return c.bundle, nil
}

// The bundle ships no config: the loader derives it with the live freeze's
// formatter. Fed the same mise output, the live freeze passes mise exactly
// that config and produces exactly the shipped frozen input.
func TestDefaultPinsCarryTheFrozenInputTheLiveFreezeProduces(t *testing.T) {
	pins := loadPinFixture(t)
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		for _, selection := range pinTools(t, pins, platform) {
			requireLiveFreezeOf(t, selection)
		}
	}
}

func requireLiveFreezeOf(t *testing.T, selection PinnedSelection) {
	t.Helper()
	var configs [][]byte
	adapter := MiseAdapter{Command: capturingMiseLockCommand{configs: &configs,
		bundle: MiseLockBundle{Lock: selection.Frozen.Lock, Files: selection.Frozen.DependencyLocks}}}
	frozen, err := adapter.FreezeInput(context.Background(),
		[]environment.Tool{{ID: selection.Tool, Backend: selection.Backend, Version: selection.Version}}, selection.Platform)
	if err != nil {
		t.Fatalf("%s/%s live freeze: %v", selection.Platform, selection.Tool, err)
	}
	if len(configs) != 1 || !bytes.Equal(configs[0], selection.Frozen.Config) {
		t.Fatalf("%s/%s mise was given %q, the bundle carries %q", selection.Platform, selection.Tool, configs, selection.Frozen.Config)
	}
	live, _ := json.Marshal(frozen)
	if sha256Hex(live) != selection.FrozenDigest() {
		t.Fatalf("%s/%s live frozen input differs from the shipped one", selection.Platform, selection.Tool)
	}
}
