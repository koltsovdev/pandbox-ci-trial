package runtimeagent

import (
	_ "embed"
	"encoding/json"
)

//go:embed src/periodic-snapshot-limit.json
var periodicSnapshotLimit []byte

// PeriodicSnapshotBytes is the raw JSON budget shared with the runtime agent.
var PeriodicSnapshotBytes = func() int {
	var bytes int
	if err := json.Unmarshal(periodicSnapshotLimit, &bytes); err != nil || bytes <= 0 {
		panic("invalid periodic snapshot limit")
	}
	return bytes
}()

// FailureDiagnostics is the same metadata-only boundary used by runtime and
// archive/build probes. Do not maintain a second subprocess error parser.
//
//go:embed src/failure-diagnostics.mjs
var FailureDiagnostics []byte

//go:embed src/probe-failure-loader.mjs
var ProbeFailureLoader []byte

//go:embed src/project-preparation.mjs
var ProjectPreparation []byte

//go:embed src/environment-context.mjs
var EnvironmentContext []byte

//go:embed src/claude-capability-probe.mjs
var ClaudeCapabilityProbe []byte

//go:embed src/claude-provider-fixture.mjs
var ClaudeProviderFixture []byte

//go:embed src/claude-probe-process.mjs
var ClaudeProbeProcess []byte

//go:embed src/claude-probe-cleanup.mjs
var ClaudeProbeCleanup []byte

//go:embed src/claude-tui-probe.mjs
var ClaudeTUIProbe []byte

//go:embed src/claude-probe-timeout.mjs
var ClaudeProbeTimeout []byte
