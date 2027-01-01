package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
)

// PreparationQueue is what is being prepared and what waits, as a device
// shows it: no build key, no worker and no text of a reason.
type PreparationQueue struct {
	WorkerState  string              `json:"worker_state"`
	ReasonCode   string              `json:"reason_code,omitempty"`
	ObservedAt   time.Time           `json:"observed_at"`
	Revision     int64               `json:"revision"`
	QueuedCount  int                 `json:"queued_count"`
	RetryCount   int                 `json:"retry_count"`
	BlockedCount int                 `json:"blocked_count"`
	Current      *PreparationJob     `json:"current"`
	Queue        *PreparationWaiting `json:"queue"`
}

// PreparationWaiting is the bounded list; Omitted jobs are outside it.
type PreparationWaiting struct {
	Items   []PreparationJob `json:"items"`
	Omitted int              `json:"omitted"`
}

// PreparationJob is one build or check. ProfileIDs may be empty.
type PreparationJob struct {
	Kind       string     `json:"kind"`
	State      string     `json:"state"`
	Stage      string     `json:"stage,omitempty"`
	ProfileIDs []string   `json:"profile_ids"`
	Component  string     `json:"component,omitempty"`
	Version    string     `json:"version,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	RetryAt    *time.Time `json:"retry_at,omitempty"`
	Position   int        `json:"position,omitempty"`
}

// FromPreparation keeps the order of the queue. Current is its first active
// job.
func FromPreparation(status tools.PreparationStatus) PreparationQueue {
	view := PreparationQueue{WorkerState: status.WorkerState, ReasonCode: status.ReasonCode, ObservedAt: status.ObservedAt, Revision: status.Revision,
		QueuedCount: status.QueuedCount, RetryCount: status.RetryCount, BlockedCount: status.BlockedCount}
	if status.Queue == nil {
		return view
	}
	view.Queue = &PreparationWaiting{Items: []PreparationJob{}, Omitted: status.Queue.Omitted}
	for _, item := range status.Queue.Items {
		job := PreparationJob{Kind: item.Kind, State: item.State, Stage: item.Stage, ProfileIDs: append([]string{}, item.ProfileIDs...),
			Component: item.Component, Version: item.Version, StartedAt: item.StartedAt, RetryAt: item.RetryAt, Position: item.Position}
		view.Queue.Items = append(view.Queue.Items, job)
		if view.Current == nil && job.State == "active" {
			view.Current = &job
		}
	}
	return view
}

// WithoutReading leaves out what differs between two readings of the same
// queue.
func (q PreparationQueue) WithoutReading() PreparationQueue {
	q.ObservedAt, q.Revision = time.Time{}, 0
	return q
}
