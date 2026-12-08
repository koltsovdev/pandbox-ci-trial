package conversation

// HistoryKeeper keeps the stored history of conversations within the
// owner's limit: it removes the oldest events and the message sets of
// settled conversations (the store's retention). V1 tells it when there is
// new work for it; it decides what, if anything, to remove, and retries its
// own failures.
type HistoryKeeper interface {
	// RequestRetention asks for a retention pass: events were stored, or a
	// conversation settled (its message set may go). Requests coalesce; one
	// made while a pass runs is not lost.
	RequestRetention(settled bool)
}

// SetHistoryKeeper sets the keeper the service asks for retention; set
// before Start.
func (s *Service) SetHistoryKeeper(keeper HistoryKeeper) { s.history = keeper }

// requestRetention asks the keeper for a pass: events were stored, or a
// conversation settled.
func (s *Service) requestRetention(settled bool) {
	if s.history != nil {
		s.history.RequestRetention(settled)
	}
}
