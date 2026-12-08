//go:build e2e

package httpapi

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type crashBarrierReader func([]byte) (int, error)

func (read crashBarrierReader) Read(p []byte) (int, error) { return read(p) }

func TestCrashBarrierPublishesOnlyCompleteJSON(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "interrupted"}[fail], func(t *testing.T) {
			name := filepath.Join(t.TempDir(), "barrier")
			interrupted := errors.New("writer interrupted")
			data := io.MultiReader(strings.NewReader(`{"window":`), crashBarrierReader(func(p []byte) (int, error) {
				if _, err := os.Stat(name); !os.IsNotExist(err) {
					t.Fatalf("partial barrier became visible: %v", err)
				}
				if fail {
					return 0, interrupted
				}
				return 0, io.EOF
			}), strings.NewReader(`"clone_running"}`))
			err := publishCrashBarrier(name, data)
			if fail {
				if !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				if _, err := os.Stat(name); !os.IsNotExist(err) {
					t.Fatalf("failed barrier was published: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if got := readCrashEvidence(t, name); got.Window != "clone_running" {
					t.Fatalf("incomplete checkpoint: %+v", got)
				}
				info, err := os.Stat(name)
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("barrier permissions: %v %v", info, err)
				}
			}
			entries, err := os.ReadDir(filepath.Dir(name))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() != "barrier" {
					t.Fatalf("temporary barrier leaked: %s", entry.Name())
				}
			}
		})
	}
}
