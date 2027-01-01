package telegram

// PollReason is why a bot stopped receiving updates, empty while it has not.
type PollReason string

const (
	PollUpdatesRejected PollReason = "updates_rejected"
	PollOtherReceiver   PollReason = "other_receiver"
)

// text is the reason as the browser shows it.
func (r PollReason) text() string {
	switch r {
	case PollUpdatesRejected:
		return "Telegram stopped accepting updates. Verify the bot token and check for another poller or webhook."
	case PollOtherReceiver:
		return "Another poller or webhook is receiving updates for this bot."
	}
	return ""
}

func (s *Service) settingsChanged() {
	if s.deps.SettingsChanged != nil {
		s.deps.SettingsChanged()
	}
}

// setPollProblem is called with s.mu held.
func (s *Service) setPollProblem(reason PollReason) {
	if s.pollProblem != reason {
		s.pollProblem = reason
		s.settingsChanged()
	}
}

// setReady follows every poll. Most of them change nothing.
func (w *worker) setReady(ready bool) {
	if w.ready.Swap(ready) != ready {
		w.service.settingsChanged()
	}
}
