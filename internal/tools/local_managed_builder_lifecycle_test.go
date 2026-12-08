package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	previousManagedID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	currentManagedID  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func managedLifecycleFixture(t *testing.T, state, history string, defined bool) (BuildxBuilder, managedBuilder, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("BUILDX_CONFIG", root)
	t.Setenv("DOCKER_CONFIG", root)
	t.Setenv("TMPDIR", root)
	b := BuildxBuilder{DockerBinary: filepath.Join(root, "docker"), ManagedBuilder: true, BuilderOwner: "installation", EngineID: "lifecycle-engine"}
	m, err := b.managedBuilder()
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON := func(name string, value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		write(name, data)
	}
	for _, policy := range []string{"old", "new"} {
		id, hash := currentManagedID, m.policy
		if policy == "old" {
			id, hash = previousManagedID, strings.Repeat("c", 64)
		}
		for _, status := range []string{"running", "stopped"} {
			writeJSON(policy+"-"+status, map[string]any{
				"Id": id, "Name": "/" + m.container,
				"Config": map[string]any{"Image": managedBuildkitImage, "Env": []string{managedBuilderOwnerEnv + "=" + m.owner, managedBuilderPolicyEnv + "=" + hash},
					"Labels": map[string]string{managedBuilderOwnerLabel: m.owner}},
				"State":      map[string]bool{"Running": status == "running"},
				"Mounts":     []any{map[string]any{"Type": "volume", "Name": m.volume, "Destination": "/var/lib/buildkit", "RW": true}},
				"HostConfig": map[string]any{"NetworkMode": "bridge", "CgroupnsMode": "private", "Memory": managedBuildkitMemory, "CpuPeriod": managedBuildkitPeriod, "CpuQuota": managedBuildkitQuota},
			})
		}
	}
	writeJSON("volume", map[string]any{"Name": m.volume, "Driver": "local", "Labels": map[string]string{managedBuilderOwnerLabel: m.owner}})
	writeJSON("definition", map[string]any{"Name": m.name, "Driver": "docker-container", "Nodes": []any{map[string]any{
		"Name": m.node, "Endpoint": "unix:///var/run/docker.sock", "DriverOpts": m.driverOptions(),
	}}})
	write("state", []byte(state))
	write("history", []byte(history))
	write("config", []byte(managedBuildkitConfig))
	write("name", []byte(m.container))
	write("volume-name", []byte(m.volume))
	write("new-id", []byte(currentManagedID))
	if defined {
		write("defined", nil)
	}
	const docker = `#!/bin/sh
root=${0%/*}
record() { printf '%s\n' "$*" >> "$root/operations"; }
state=$(cat "$root/state")
case "$1 $2" in
  'buildx ls') if [ -f "$root/defined" ]; then cat "$root/definition"; fi;;
  'buildx history')
    record history
    case "$(cat "$root/history")" in
      once) echo active; printf empty > "$root/history";;
      always) echo active;;
      broken) exit 1;;
    esac;;
  'buildx rm')
    test "$3 $4" = '--keep-daemon --keep-state' || exit 97
    record forget-definition; rm "$root/defined";;
  'buildx create') record define; touch "$root/defined";;
  'container inspect')
    if [ "$state" = absent ]; then printf 'No such container: %s\n' "$(cat "$root/name")" >&2; exit 1; fi
    cat "$root/$state";;
  'container stop') record "stop $5"; printf '%s-stopped' "${state%-running}" > "$root/state";;
  'container rm') record "remove $3"; printf absent > "$root/state";;
  'container create')
    case " $* " in *" --volume $(cat "$root/volume-name"):/var/lib/buildkit "*) ;; *) exit 98;; esac
    record create; printf new-stopped > "$root/state"; cat "$root/new-id";;
  'container start') record "start $3"; printf '%s-running' "${state%-stopped}" > "$root/state";;
  'volume inspect') cat "$root/volume";;
  'image inspect') printf 'sha256:%s\n' "$(cat "$root/new-id")";;
  cp\ *) ;;
  exec\ *) case "$3" in cat) cat "$root/config";; buildctl) :;; *) exit 99;; esac;;
  'info --format') echo '{"ID":"lifecycle-engine","OSType":"linux","Architecture":"amd64","CgroupVersion":"2"}';;
  *) echo "unsupported fixture command: $*" >&2; exit 96;;
esac
`
	if err := os.WriteFile(b.DockerBinary, []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	return b, m, root
}

func managedFixtureOperations(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "operations"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

func TestManagedBuilderBindingObservesAllContainerStates(t *testing.T) {
	for _, tc := range []struct{ state, id string }{{"new-running", currentManagedID}, {"new-stopped", currentManagedID}, {"absent", ""}} {
		t.Run(tc.state, func(t *testing.T) {
			b, m, root := managedLifecycleFixture(t, tc.state, "empty", true)
			binding, err := b.BuilderBinding(t.Context())
			if err != nil || !binding.Bound || binding.Name != m.name || binding.EngineID != b.EngineID || binding.ContainerID != tc.id {
				t.Fatalf("binding %+v, error %v", binding, err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := b.BuilderBinding(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("storage observation ignored caller cancellation: %v", err)
			}
			if got := managedFixtureOperations(t, root); got != "" {
				t.Fatalf("storage observation mutated the builder: %s", got)
			}
		})
	}
}
