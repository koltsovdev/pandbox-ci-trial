package docker

import (
	"maps"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestResourceContainerKind(t *testing.T) {
	ownedManager := map[string]string{
		"io.pandbox.install.managed": "true",
		"io.pandbox.install.project": "owner",
		"com.docker.compose.project": "owner",
		"com.docker.compose.service": "pandbox",
	}
	withLabel := func(key, value string) map[string]string {
		labels := maps.Clone(ownedManager)
		labels[key] = value
		return labels
	}
	for _, test := range []struct {
		name, owner, image, session string
		labels                      map[string]string
		want                        appRuntime.ResourceContainerKind
	}{
		{name: "session takes precedence", owner: "owner", image: "moby/buildkit:fixture", session: "s", labels: ownedManager, want: appRuntime.ResourceSandbox},
		{name: "owned Manager", owner: "owner", labels: ownedManager, want: appRuntime.ResourceManager},
		{name: "owned Mongo", owner: "owner", labels: withLabel("com.docker.compose.service", "mongo"), want: appRuntime.ResourceMongo},
		{name: "unknown service", owner: "owner", labels: withLabel("com.docker.compose.service", "other")},
		{name: "missing deployment owner", labels: ownedManager},
		{name: "foreign installation", owner: "owner", labels: withLabel("io.pandbox.install.project", "neighbor")},
		{name: "foreign Compose project", owner: "owner", labels: withLabel("com.docker.compose.project", "neighbor")},
		{name: "unmanaged", owner: "owner", labels: withLabel("io.pandbox.install.managed", "false")},
		{name: "BuildKit owner label", labels: map[string]string{"io.pandbox.buildkit.owner": "builder"}, want: appRuntime.ResourceBuildKit},
		{name: "BuildKit image tag", image: "moby/buildkit:fixture", want: appRuntime.ResourceBuildKit},
		{name: "BuildKit image digest", image: "moby/buildkit@sha256:fixture", want: appRuntime.ResourceBuildKit},
		{name: "Mongo image tag", image: "mongo:fixture", want: appRuntime.ResourceMongo},
		{name: "Mongo image digest", image: "mongo@sha256:fixture", want: appRuntime.ResourceMongo},
		{name: "unclassified", image: "fixture:latest"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := &Runtime{deploymentOwner: test.owner}
			if got := runtime.resourceContainerKind(test.labels, test.image, test.session); got != test.want {
				t.Errorf("kind = %q, want %q", got, test.want)
			}
		})
	}
}
