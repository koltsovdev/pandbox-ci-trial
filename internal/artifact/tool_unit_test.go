package artifact

import (
	"reflect"
	"strings"
	"testing"
)

func TestToolUnitInstallationAndVerificationIdentities(t *testing.T) {
	inputs := ToolInputs{Platform: "linux/amd64", Backend: "npm:@openai/codex", Tool: "codex", Version: "0.157.0", SourceIdentity: "dist", Integrity: "sha512-synthetic", Recipe: "npm-v1", BaseABI: "bookworm-node22"}
	installed := inputs.InstalledKey("lock")
	if installed == inputs.InstalledKey("different lock") {
		t.Fatal("a changed frozen lock reused the installed bytes")
	}
	other := inputs
	other.BaseABI = "bookworm-node24"
	if other.QueueKey() == inputs.QueueKey() {
		t.Fatal("an incompatible base reused the installation request")
	}
	verify := ToolUnitVerification{Base: LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: inputs.Platform}, Runtime: "runtime", Policy: "policy"}
	next := verify
	next.Base.ImageID = "sha256:" + strings.Repeat("b", 64)
	if verify.Key(installed) == next.Key(installed) {
		t.Fatal("a changed exact base reused the verification receipt")
	}
}

func TestComposeToolLaunchPreservesOrderAndRejectsCollisions(t *testing.T) {
	unit := func(id, executable string) ToolUnit {
		return ToolUnit{QueueKey: strings.Repeat(id, 64), InstallKey: strings.Repeat(id, 64), ManifestSHA256: strings.Repeat("a", 64),
			Verification: strings.Repeat("b", 64), AttemptID: "attempt-" + id, EngineID: "engine", Volume: "pandbox-install-unit-" + id,
			Exports: ToolExports{BinDirectories: []string{"bin"}, Executables: []string{executable}}}
	}
	first, second := unit("1", "codex"), unit("2", "node")
	launch, err := ComposeToolLaunch([]ToolUnit{second, first})
	if err != nil || !reflect.DeepEqual(launch.Path, []string{second.Root() + "/bin", first.Root() + "/bin"}) {
		t.Fatalf("launch projection = %+v, %v", launch, err)
	}
	second.Exports.Executables = []string{"codex"}
	if _, err := ComposeToolLaunch([]ToolUnit{first, second}); err == nil {
		t.Fatal("accepted two providers of the same executable")
	}
	second.Exports.Executables = []string{"node"}
	second.Exports.BinDirectories = []string{"../../bin"}
	if _, err := ComposeToolLaunch([]ToolUnit{first, second}); err == nil {
		t.Fatal("accepted an executable path outside its tool unit")
	}
}
