package runtime

import (
	"errors"
	"testing"
)

func TestWorkspaceLimitSettingsValidateEngineBounds(t *testing.T) {
	capacity := &EngineCapacity{CPUs: 8, MemoryBytes: 7*BytesPerGB + BytesPerGB/2}
	for _, test := range []struct {
		name      string
		cpu       int
		memory    int64
		capacity  *EngineCapacity
		wantQuota int64
		wantError error
	}{
		{"minimum", 10, 1, capacity, 800_000_000, nil},
		{"whole-engine-CPU", 100, 7, capacity, 8_000_000_000, nil},
		{"zero-CPU", 0, 1, capacity, 0, ErrInvalidWorkspaceLimits},
		{"CPU-step", 15, 1, capacity, 0, ErrInvalidWorkspaceLimits},
		{"CPU-maximum", 110, 1, capacity, 0, ErrInvalidWorkspaceLimits},
		{"zero-memory", 10, 0, capacity, 0, ErrInvalidWorkspaceLimits},
		{"whole-GB-maximum", 10, 8, capacity, 0, ErrInvalidWorkspaceLimits},
		{"unknown-capacity", 10, 1, nil, 0, ErrWorkspaceCapacityUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			saved, err := NewWorkspaceLimitSettings(4, test.cpu, test.memory, test.capacity)
			if !errors.Is(err, test.wantError) {
				t.Fatalf("settings = %+v, err = %v", saved, err)
			}
			if err == nil {
				quota, err := saved.NanoCPUs(test.capacity)
				if err != nil || quota != test.wantQuota || saved.Revision != 5 || saved.CPUPercent != test.cpu || saved.MemoryGB != test.memory {
					t.Fatalf("settings = %+v, quota = %d, err = %v", saved, quota, err)
				}
			}
		})
	}
}
