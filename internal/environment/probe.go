package environment

import "time"

// ConfirmationClaimLease is the lease stored by old Workers. A legacy
// input row that is already claimed must outlive the owner's original attempt.
const ConfirmationClaimLease = 4*time.Minute + 10*time.Second
