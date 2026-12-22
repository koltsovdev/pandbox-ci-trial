package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/koltsovdev/pandbox/internal/environment"
)

var playwrightVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[a-z0-9.-]+)?$`)

// PlaywrightBrowserAdapter freezes npm's package graph before artifact
// admission. The image build consumes only this lock and the exact version.
type PlaywrightBrowserAdapter struct {
	Client    *http.Client
	Registry  string
	NPMBinary string
}

func (a PlaywrightBrowserAdapter) FreezeRecord(ctx context.Context, choice environment.BrowserChoice, release ComponentRelease) (environment.BrowserChoice, []byte, []byte, error) {
	if choice.ID != "playwright-chromium" || !playwrightVersion.MatchString(release.Version) || !strings.HasPrefix(release.Integrity, "sha512-") {
		return environment.BrowserChoice{}, nil, nil, errors.New("invalid frozen Playwright identity")
	}
	packageJSON, err := json.Marshal(map[string]any{"name": "pandbox-browser", "version": "1.0.0", "private": true, "dependencies": map[string]string{"playwright": release.Version}})
	if err != nil {
		return environment.BrowserChoice{}, nil, nil, err
	}
	directory, err := os.MkdirTemp("", "pandbox-browser-lock-")
	if err != nil {
		return environment.BrowserChoice{}, nil, nil, err
	}
	defer os.RemoveAll(directory)
	if err := os.WriteFile(filepath.Join(directory, "package.json"), packageJSON, 0o600); err != nil {
		return environment.BrowserChoice{}, nil, nil, err
	}
	binary := a.NPMBinary
	if binary == "" {
		binary = "/usr/bin/npm"
	}
	command := exec.Command(binary, "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund", "--prefix", directory)
	command.Env = append(os.Environ(), "NPM_CONFIG_USERCONFIG=/dev/null", "NPM_CONFIG_CACHE="+filepath.Join(directory, "cache"))
	output, err := runOwnedCommand(ctx, command)
	if err != nil {
		return environment.BrowserChoice{}, nil, nil, classifyUpstreamCommand(err, output, "freezing_inputs", browserLockSource, ctx.Err())
	}
	lock, err := os.ReadFile(filepath.Join(directory, "package-lock.json"))
	if err != nil {
		return environment.BrowserChoice{}, nil, nil, err
	}
	var parsed struct {
		Packages map[string]struct {
			Version   string `json:"version"`
			Integrity string `json:"integrity"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(lock, &parsed); err != nil {
		return environment.BrowserChoice{}, nil, nil, err
	}
	actual := parsed.Packages["node_modules/playwright"]
	if actual.Version != release.Version || actual.Integrity != release.Integrity {
		return environment.BrowserChoice{}, nil, nil, errors.New("playwright npm lock does not match the resolved release")
	}
	return environment.BrowserChoice{ID: choice.ID, Selector: choice.Selector, Version: release.Version, Integrity: release.Integrity}, packageJSON, lock, nil
}
