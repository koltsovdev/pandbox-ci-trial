// Command pandbox-default-pins generates the Default tool pins a release
// ships and prints their frozen digests. It is a build tool: no image
// contains it.
//
//	pandbox-default-pins generate -mise PATH -out DIR [-version tool=version]...
//	pandbox-default-pins digests [-dir DIR]
//
// generate resolves the four Default tools through the pinned mise and the
// public providers as a Worker does, freezes them for linux/amd64 and
// linux/arm64, writes the bundle into DIR, which must be new or empty, and
// reads it back through the loader. Use a temporary directory outside
// internal/tools/defaultpins, and regenerate before native qualification.
// Only after it succeeds, replace internal/tools/defaultpins with DIR's
// contents. The mise must be the
// pinned build for this host; it runs with the Worker's closed environment.
//
// digests prints one JSON line per selection with the digest a Worker stores
// as tool_units.frozen_digest; without -dir it reads the bundle embedded in
// this build.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "pandbox-default-pins:", err)
		os.Exit(1)
	}
}

const usage = "usage: pandbox-default-pins generate -mise PATH -out NEW_OR_EMPTY_DIR [-version tool=version]... | digests [-dir DIR]"

// outHint is shown with generate's usage and in its -out help.
const outHint = "Use a temporary directory outside internal/tools/defaultpins, and regenerate before native qualification."

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "generate":
		return generate(ctx, args[1:], stdout, stderr)
	case "digests":
		return digests(args[1:], stdout, stderr)
	default:
		return errors.New(usage)
	}
}

type versionFlags map[string]string

func (v versionFlags) String() string { return fmt.Sprint(map[string]string(v)) }

func (v versionFlags) Set(value string) error {
	tool, version, ok := strings.Cut(value, "=")
	if !ok || tool == "" || version == "" {
		return errors.New("want tool=version")
	}
	v[tool] = version
	return nil
}

func generate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("generate", flag.ContinueOnError)
	set.SetOutput(stderr)
	mise := set.String("mise", "", "the pinned mise binary for this host")
	out := set.String("out", "", "new or empty directory for the bundle; replace the shipped bundle with it after success. "+outHint)
	versions := versionFlags{}
	set.Var(versions, "version", "exact version for a tool, tool=version (repeatable)")
	if err := set.Parse(args); err != nil {
		return err
	}
	if *mise == "" || *out == "" || set.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, outHint)
		return errors.New(usage)
	}
	if err := tools.DefaultPinsOutputReady(*out); err != nil {
		return err
	}
	// LocalMiseCommand runs only an absolute binary path.
	binary, err := filepath.Abs(*mise)
	if err != nil {
		return err
	}
	if err := checkPinnedMise(binary); err != nil {
		return err
	}
	caches, err := os.MkdirTemp("", "pandbox-default-pins-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(caches)
	// The Worker image has node on its default search path; mise needs it
	// for npm tools.
	searchPath := "/usr/local/bin:/usr/bin:/bin"
	if node, err := exec.LookPath("node"); err == nil {
		searchPath = filepath.Dir(node) + ":" + searchPath
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	sources := tools.DefaultPinSources{
		Mise:      tools.MiseAdapter{Command: tools.LocalMiseCommand{Binary: binary, SearchPath: searchPath, CacheRoot: caches}},
		Providers: tools.PublicDefaultPinProviders,
		Versions:  versions,
	}
	selections, err := tools.ResolveDefaultPins(ctx, sources)
	if err != nil {
		return err
	}
	if err := tools.WriteDefaultPins(*out, tools.DefaultPinTools(), selections); err != nil {
		return err
	}
	return printDigests(stdout, selections)
}

// checkPinnedMise accepts only the mise build this host's Worker runs.
func checkPinnedMise(binary string) error {
	platform := "linux/" + runtime.GOARCH
	identity, err := tools.WorkspaceInstallerIdentity(platform)
	if err != nil {
		return err
	}
	contents, err := os.ReadFile(binary)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(contents)
	if want := identity[strings.LastIndex(identity, ":")+1:]; hex.EncodeToString(digest[:]) != want {
		return fmt.Errorf("%s is not the pinned mise for %s (%s)", binary, platform, identity)
	}
	return nil
}

func digests(args []string, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("digests", flag.ContinueOnError)
	set.SetOutput(stderr)
	dir := set.String("dir", "", "bundle directory; the embedded bundle when empty")
	if err := set.Parse(args); err != nil {
		return err
	}
	if set.NArg() != 0 {
		return errors.New(usage)
	}
	pins, err := tools.ShippedDefaultPins()
	if *dir != "" {
		pins, err = tools.LoadDefaultPins(os.DirFS(*dir))
	}
	if err != nil {
		return err
	}
	var selections []tools.PinnedSelection
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		platformSelections, err := pins.Tools(platform)
		if err != nil {
			return err
		}
		selections = append(selections, platformSelections...)
	}
	return printDigests(stdout, selections)
}

func printDigests(stdout io.Writer, selections []tools.PinnedSelection) error {
	encoder := json.NewEncoder(stdout)
	for _, selection := range selections {
		line := struct {
			Platform     string `json:"platform"`
			Tool         string `json:"tool"`
			Version      string `json:"version"`
			FrozenDigest string `json:"frozen_digest"`
		}{selection.Platform, selection.Tool, selection.Version, selection.FrozenDigest()}
		if err := encoder.Encode(line); err != nil {
			return err
		}
	}
	return nil
}
