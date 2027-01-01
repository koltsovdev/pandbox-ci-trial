package storage

import (
	"context"
	"time"
)

type StatisticsView struct {
	Breakdown      *DiskAccounting `json:"breakdown,omitempty"`
	BreakdownStale bool            `json:"breakdown_stale,omitempty"`
	Refresh        Refresh         `json:"refresh"`
}

func (s Service) StatisticsView(ctx context.Context) (StatisticsView, error) {
	state, _, err := s.Repository.StatisticsStorageState(ctx)
	if err != nil {
		return StatisticsView{}, err
	}
	v := s.view(state)
	return StatisticsView{Breakdown: v.Breakdown, BreakdownStale: v.BreakdownStale, Refresh: v.Refresh}, nil
}

type StatisticsVersion struct {
	Requested, Completed                             int64
	RequestedAt, SnapshotAt, AccountingAt, FailureAt time.Time
	Schedule                                         MeasurementSchedule
}

func (s Service) StatisticsVersion(ctx context.Context) (StatisticsVersion, error) {
	v, err := s.Repository.StatisticsStorageVersion(ctx)
	if !v.Schedule.Until.After(s.now()) {
		v.Schedule = MeasurementSchedule{}
	}
	return v, err
}

func measurementRefresh(state State, now time.Time) Refresh {
	refresh := Refresh{RequestedRevision: state.Requested, CompletedRevision: state.Completed}
	if state.Requested <= state.Completed {
		return refresh
	}
	refresh.Pending, refresh.State, refresh.Reason = true, "queued", ReasonWaitingForWorker
	if !state.RequestedAt.IsZero() {
		refresh.RequestedAt = &state.RequestedAt
	}
	if schedule := state.Schedule; schedule != nil && schedule.Until.After(now) {
		refresh.Reason = schedule.Reason
		switch schedule.Reason {
		case ReasonMeasurementInProgress:
			if schedule.Revision == state.Requested {
				refresh.State = "measuring"
			}
		case ReasonStabilizing, ReasonCooldown:
			refresh.NotBefore = &schedule.Until
		}
	}
	return refresh
}
