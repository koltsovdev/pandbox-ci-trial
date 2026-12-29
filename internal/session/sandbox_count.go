package session

import "errors"

const (
	// DefaultSandboxLimit applies until the owner saves a maximum.
	DefaultSandboxLimit = 32
	// MaxSandboxLimit is the highest maximum the owner can save. The stored
	// slot range and the runtime's sandbox list cover it.
	MaxSandboxLimit = 100
)

var (
	ErrInvalidSandboxMaximum = errors.New("invalid sandbox maximum")
	ErrSandboxCountConflict  = errors.New("sandbox maximum revision conflict")
)

// SandboxCount is how many sandboxes the owner has and may have. Used counts
// what creation counts, so it can exceed a lowered Maximum. Revision 0: no
// maximum was ever saved.
type SandboxCount struct {
	Used     int   `json:"used"`
	Maximum  int   `json:"maximum"`
	Ceiling  int   `json:"ceiling"`
	Revision int64 `json:"revision"`
}
