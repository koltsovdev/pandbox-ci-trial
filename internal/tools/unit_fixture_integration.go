//go:build integration

package tools

import (
	"context"
	_ "embed"
	"net/url"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

//go:embed testdata/tool-unit-fixture-sources.json
var ToolUnitFixtureSources []byte

// ToolUnitFixtureVerification returns the same identity the Worker reads from
// the base, without installing a tool to populate a fixture receipt.
func (b BuildxBuilder) ToolUnitFixtureVerification(ctx context.Context, image string) (artifact.ToolUnitVerification, error) {
	verification, _, err := b.toolUnitBase(ctx, image)
	return verification, err
}

// ToolUnitFixtureTarget returns the target and the unit jobs the Worker
// derives for a definition on this builder's base, so a fixture can persist a
// profile exactly as an earlier Worker left it.
func (b BuildxBuilder) ToolUnitFixtureTarget(ctx context.Context, image string, definition environment.Definition, catalogs map[string]ComponentCatalog, now time.Time) (environment.Resolution, []ToolUnitJob, error) {
	verification, abi, err := b.toolUnitBase(ctx, image)
	if err != nil {
		return environment.Resolution{}, nil, err
	}
	return resolveToolComposition(definition, catalogs, unitProfileBase{Verification: verification, ABI: abi}, now)
}

// WithToolUnitFixtureSource keeps the installer and the local npm fixture in
// the same job container network namespace. Production always uses the
// ordinary Docker bridge and the registry recorded by the installer.
func (b BuildxBuilder) WithToolUnitFixtureSource(containerID, registry string) BuildxBuilder {
	origin, err := url.Parse(registry)
	if err != nil || origin.Scheme != "http" || origin.User != nil || origin.Hostname() != "127.0.0.1" ||
		origin.Port() == "" || origin.Path != "" ||
		!fullContainerID.MatchString(containerID) || strings.ContainsAny(registry, "?#") {
		panic("invalid tool unit fixture source")
	}
	b.unitInstallNetwork = "container:" + containerID
	b.unitInstallRegistry = registry
	return b
}
