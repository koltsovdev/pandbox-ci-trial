//go:build e2e

package httpapi

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

func ciResourceLabels(t *testing.T) map[string]string {
	t.Helper()
	labels := map[string]string{}
	raw := os.Getenv("PANDBOX_RESOURCE_LABELS")
	if raw == "" {
		return labels
	}
	if err := json.Unmarshal([]byte(raw), &labels); err != nil {
		t.Fatalf("decode PANDBOX_RESOURCE_LABELS: %v", err)
	}
	return labels
}

// These installations are test-owned. Label the named projection volume before
// Docker can implicitly create it from a container mount without CI ownership.
// The existing CI owner reaper remains the sole teardown owner, including
// when a crash child loses its finalizer. Production installations are unchanged.
func prepareCIAuthVolume(t *testing.T, installationID string) {
	t.Helper()
	labels := ciResourceLabels(t)
	if len(labels) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	name := "pandbox-" + installationID + "-codex-auth"
	labels["io.pandbox.test.installation"] = installationID
	created, err := docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: labels})
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range labels {
		if created.Volume.Labels[key] != value {
			t.Fatalf("auth volume ownership mismatch: %s", key)
		}
	}
}
