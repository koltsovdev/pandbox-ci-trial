package runtime

import (
	"context"
	"time"
)

// ResourceSampling reads individual observations without waiting for a CPU pair.
type ResourceSampling interface {
	DiscoverResources(context.Context) (ResourceInventory, error)
	ReadResourceCounters(context.Context, string) (ResourceCounters, error)
}

type ResourceInventory struct {
	EngineID    string
	CPUs        int
	MemoryBytes int64
	ObservedAt  time.Time
	Containers  []ResourceContainer
}

type ResourceContainer struct {
	ID, SessionID, Status, Incarnation string
	Kind                               ResourceContainerKind
	// EarliestStart is a lower bound on the start time inferred from Docker's
	// running status. It can advance past an earlier sample after a restart.
	EarliestStart time.Time
	LatestStart   time.Time
	StartedAt     time.Time
}

type ResourceContainerKind string

const (
	ResourceManager  ResourceContainerKind = "manager"
	ResourceMongo    ResourceContainerKind = "mongo"
	ResourceBuildKit ResourceContainerKind = "buildkit"
	ResourceSandbox  ResourceContainerKind = "sandbox"
)

type ResourceCounters struct {
	ReadAt      time.Time
	CPUTime     uint64 // cumulative Linux CPU time in nanoseconds
	SystemTime  uint64
	HasCPU      bool
	MemoryBytes *uint64
}
