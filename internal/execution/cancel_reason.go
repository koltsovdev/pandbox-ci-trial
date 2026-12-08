package execution

// CancelReason is the bounded set of causes V1 records for a cancellation.
// The public cancel API always means user_requested.
type CancelReason string

const (
	CancelUserRequested CancelReason = "user_requested"
	// CancelPairIdle: a pair stopped its process after the idle period.
	CancelPairIdle CancelReason = "pair_idle"
)

func (r CancelReason) Valid() bool { return r == CancelUserRequested || r == CancelPairIdle }

// orDefault reads a stored reason; records canceled before reasons existed
// were user requests.
func (r CancelReason) orDefault() CancelReason {
	if r.Valid() {
		return r
	}
	return CancelUserRequested
}
