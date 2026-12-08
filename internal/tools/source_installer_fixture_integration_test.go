//go:build toolintegration

package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The fixture owns exactly two aliases and its private recipe/layout tree.
type sourceInstallerFixture struct{ root, parent, child string }

func newSourceInstallerFixture(t *testing.T) sourceInstallerFixture {
	t.Helper()
	identity := time.Now().UnixNano()
	fixture := sourceInstallerFixture{root: t.TempDir(), parent: fmt.Sprintf("pandbox-source-parent:%d", identity), child: fmt.Sprintf("pandbox-source-child:%d", identity)}
	t.Cleanup(func() { fixture.cleanup(t) })
	fixture.writeRecipe(t, "parent", "FROM scratch\nCOPY marker /parent\n")
	fixture.writeRecipe(t, "child", "FROM "+fixture.parent+"\nCOPY marker /child\n")
	return fixture
}

func (f sourceInstallerFixture) writeRecipe(t *testing.T, name, dockerfile string) {
	t.Helper()
	directory := filepath.Join(f.root, name)
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	for filename, contents := range map[string]string{"Dockerfile": dockerfile, "marker": name} {
		if err := os.WriteFile(filepath.Join(directory, filename), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func (f sourceInstallerFixture) cleanup(t *testing.T) {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if output, err := runOwnedCommand(ctx, exec.Command("docker", "image", "rm", f.child, f.parent)); err != nil {
		t.Errorf("source fixture alias cleanup unconfirmed: %v %s", err, output)
	}
}
