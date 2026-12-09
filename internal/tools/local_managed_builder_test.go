package tools

import (
	"strings"
	"testing"

	"github.com/distribution/reference"
)

func TestManagedBuildxCannotBootstrapOnNameLoss(t *testing.T) {
	if _, err := reference.ParseNormalizedNamed(managedBootstrapImage); err == nil {
		t.Fatal("the Docker container driver can resolve its fallback image")
	}
}

func TestManagedBuildKitConfigMatchesOnlyReleasePolicy(t *testing.T) {
	buildxFormat := "\n[worker]\n\n  [worker.oci]\n    enabled = true\n    gc = true\n    max-parallelism = 1\n    maxUsedSpace = \"8GB\"\n    minFreeSpace = \"4GB\"\n    reservedSpace = \"1GB\"\n\n  [worker.containerd]\n    enabled = false\n"
	if !managedBuildkitConfigMatches(buildxFormat) {
		t.Fatal("Buildx TOML formatting did not match the release policy")
	}
	for _, changed := range []string{
		strings.Replace(buildxFormat, "max-parallelism = 1", "max-parallelism = 2", 1),
		strings.Replace(buildxFormat, "8GB", "80GB", 1),
		strings.Replace(buildxFormat, "enabled = false", "enabled = true", 1),
	} {
		if managedBuildkitConfigMatches(changed) {
			t.Fatalf("changed worker policy passed: %s", changed)
		}
	}
}
