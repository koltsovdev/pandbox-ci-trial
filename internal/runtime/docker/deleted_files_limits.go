package docker

import (
	"errors"
	"time"
)

const (
	deletedFilesPassTimeout        = 45 * time.Second
	deletedFilesCollectionInterval = time.Minute
	diskPressureTimeout            = 8 * time.Second
	runningDiskProbeTimeout        = 4 * time.Second
	diskProbeGrace                 = time.Second
	retainedDiskProbeTimeout       = 5 * time.Second
	retainedProbeLifetime          = 30 * time.Second
	retainedProbeCleanupTimeout    = 5 * time.Second
	maxDiskProbeOutput             = 64 << 10
	minimumWorkspaceFreeBytes      = 1 << 30
	minimumWorkspaceFreeFraction   = 0.05
)

var errDiskCapacityUnavailable = errors.New("workspace capacity could not be measured")
