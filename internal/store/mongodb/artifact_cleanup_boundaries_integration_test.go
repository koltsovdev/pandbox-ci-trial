//go:build integration

package mongodb

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/tools"
)

// The foreign-Engine case covers image cleanup only. The legacy smoke sweep
// runs before the saved attempt's Engine is checked.
func TestArtifactCleanupFencesNewerSmokeAndForeignEngine(t *testing.T) {
	const owner = "cleanup-installation"
	key := strings.Repeat("a", 64)
	oldID, newID := strings.Repeat("b", 64), strings.Repeat("c", 64)
	smokeLabels := func(worker string, generation int) string {
		attempt := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d", key, worker, generation))
		return fmt.Sprintf(`{"io.pandbox.tool-smoke":"true","io.pandbox.tool-owner":%q,"io.pandbox.tool-build-key":%q,"io.pandbox.tool-attempt":%q,"io.pandbox.tool-claimant":%q,"io.pandbox.tool-generation":%q}`,
			owner, key, hex.EncodeToString(attempt[:]), worker, fmt.Sprint(generation))
	}

	for _, foreign := range []bool{false, true} {
		name := "newer smoke"
		if foreign {
			name = "foreign image engine"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			binary, trace := filepath.Join(dir, "docker"), filepath.Join(dir, "commands")
			t.Setenv("PANDBOX_TEST_TRACE", trace)
			if foreign {
				t.Setenv("PANDBOX_TEST_FOREIGN_ENGINE", "1")
			} else {
				t.Setenv("PANDBOX_TEST_FOREIGN_ENGINE", "")
			}
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >>"$PANDBOX_TEST_TRACE"
case "$1 ${2:-}" in
  'ps -aq')
    if [ -z "$PANDBOX_TEST_FOREIGN_ENGINE" ]; then printf '%%s\n' '%s' '%s'; fi ;;
  'container inspect')
    case "$5" in
      '%s') printf '%%s\n' '%s' ;;
      '%s') printf '%%s\n' '%s' ;;
      *) exit 97 ;;
    esac ;;
  'rm -f') ;;
  'info --format') printf '%%s\n' '{"ID":"local-engine","OSType":"linux","Architecture":"x86_64"}' ;;
  *) exit 98 ;;
esac
`, oldID, newID, oldID, smokeLabels("old-worker", 7), newID, smokeLabels("new-worker", 8))
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			builder := tools.BuildxBuilder{DockerBinary: binary, OwnerScope: owner, EngineID: "local-engine"}
			row := tools.Artifact{BuildKey: key, Platform: "linux/amd64", Claimant: "old-worker",
				Generation: 7, Status: tools.ArtifactFailed}
			if foreign {
				id := strings.Repeat("d", 64)
				row.Attempt = &tools.MaterializationAttempt{ID: id, EngineID: "foreign-engine",
					Locator: "pandbox-artifact:" + id, Dispatched: true, Finished: true}
			}
			cleanupErr := builder.CleanupArtifactResources(t.Context(), row)
			output, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			commands := strings.Split(strings.TrimSpace(string(output)), "\n")
			if foreign {
				if cleanupErr == nil || !strings.Contains(cleanupErr.Error(), "belongs to another Engine or platform") {
					t.Fatalf("foreign image cleanup did not refuse at the Engine fence: %v", cleanupErr)
				}
				if len(commands) != 2 || !strings.HasPrefix(commands[0], "ps -aq ") || commands[1] != "info --format {{json .}}" {
					t.Fatalf("foreign Engine reached image inspection or a destructive command: %s", output)
				}
				return
			}
			if cleanupErr != nil {
				t.Fatal(cleanupErr)
			}
			if !slices.Contains(commands, "container inspect --format {{json .Config.Labels}} "+newID) ||
				!slices.Contains(commands, "rm -f "+oldID) || slices.Contains(commands, "rm -f "+newID) {
				t.Fatalf("cleanup must remove the old smoke container and preserve the newer one: %s", output)
			}
		})
	}
}
