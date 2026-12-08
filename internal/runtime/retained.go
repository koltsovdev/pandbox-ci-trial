package runtime

import (
	"context"
	"errors"
)

// ErrRetainedVolumeMissing reports that a volume a retained container mounts
// does not exist. Starting the container could make Docker create an empty
// volume in its place, so the start is refused.
var ErrRetainedVolumeMissing = errors.New("retained sandbox volume is missing")

// ErrRetainedVolumeChanged reports that a volume differs from the one
// observed before the start: another name, mount, owner or creation time.
var ErrRetainedVolumeChanged = errors.New("retained sandbox volume changed")

// RetainedVolume is one volume mount of a retained container, as Docker
// reports it. CreatedAt is Docker's own text, compared exactly.
type RetainedVolume struct {
	Container   string `bson:"container" json:"-"`
	Destination string `bson:"destination" json:"-"`
	Name        string `bson:"name" json:"-"`
	CreatedAt   string `bson:"created_at,omitempty" json:"-"`
}

// RetainedVolumesMatch reports whether every volume of container in want is
// mounted at the same destination with the same name and creation time.
func RetainedVolumesMatch(want, got []RetainedVolume, container string) bool {
	for _, expected := range want {
		if expected.Container != container {
			continue
		}
		matched := false
		for _, actual := range got {
			if actual.Destination == expected.Destination {
				matched = actual.Name == expected.Name && actual.CreatedAt == expected.CreatedAt
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// RetainedContainer is the observation of a retained workspace or service
// container: its identity, whether it runs, Docker's start and finish times
// of its last run, and the volumes it mounts.
type RetainedContainer struct {
	Sandbox    Sandbox
	StartedAt  string
	FinishedAt string
	Volumes    []RetainedVolume
}

// RetainedRuntime starts again a sandbox container that was started before
// and has stopped, without creating anything: its identity and every volume
// it mounts are verified first, and the volumes are compared with an earlier
// observation after the start.
type RetainedRuntime interface {
	// InspectRetainedWorkspace observes the workspace container of expected
	// and the volumes it mounts. A missing volume is ErrRetainedVolumeMissing.
	InspectRetainedWorkspace(context.Context, Sandbox) (RetainedContainer, error)
	// StartRetainedWorkspace starts the stopped workspace container when its
	// volumes still match want. It returns the observation after the start.
	StartRetainedWorkspace(context.Context, Sandbox, []RetainedVolume) (RetainedContainer, error)
	// InspectRetainedService observes one service container and its data
	// volume, verifying the labels of both.
	InspectRetainedService(context.Context, ServiceResourceSpec) (RetainedContainer, error)
}
