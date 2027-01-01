package resourcegroup

import "errors"

// The probe binary and Manager ship in different images. Only this exit
// code identifies a missing kernel interface. Older probes report 1.
const ProbeKillMissing = 78

var ErrKillMissing = errors.New("cgroup.kill is missing (requires Linux 5.14 or a kernel with the feature backported)")
