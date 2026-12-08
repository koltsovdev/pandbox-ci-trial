package httpapi

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/storage"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

const (
	maxJSONSafeInteger     = (1 << 53) - 1
	maxStatisticsSandboxID = 128
)

type statisticsControl struct {
	Type      string `json:"type"`
	RequestID uint64 `json:"request_id"`
	Range     string `json:"range"`
	Sandbox   string `json:"sandbox"`
}

type statisticsRequest struct {
	ID      uint64
	Range   resources.Range
	Sandbox string
}

type statisticsMessage struct {
	Type      string                  `json:"type"`
	RequestID uint64                  `json:"request_id"`
	Data      *resources.Statistics   `json:"data,omitempty"`
	Storage   *storage.StatisticsView `json:"storage,omitempty"`
	Reason    string                  `json:"reason,omitempty"`
}

type workspaceStatistics struct {
	feed           *statisticsFeed
	subscription   *workspace.Subscription
	owner          string
	wake           chan struct{}
	writtenStorage atomic.Uint64

	mu         sync.Mutex
	request    statisticsRequest
	generation uint64
	cancelRead context.CancelFunc
	closed     bool
}

func newWorkspaceStatistics(ctx context.Context, feed *statisticsFeed, subscription *workspace.Subscription, owner string) *workspaceStatistics {
	stream := &workspaceStatistics{feed: feed, subscription: subscription, owner: owner, wake: make(chan struct{}, 1)}
	go stream.run(ctx)
	return stream
}

func (s *workspaceStatistics) control(c statisticsControl) {
	if c.Type == "statistics.unsubscribe" {
		s.replaceRequest(statisticsRequest{}, false)
		return
	}
	period, ok := resources.ParseRange(c.Range)
	if !ok || c.RequestID == 0 || c.RequestID > maxJSONSafeInteger || len(c.Sandbox) > maxStatisticsSandboxID {
		return
	}
	s.replaceRequest(statisticsRequest{ID: c.RequestID, Range: period, Sandbox: c.Sandbox}, false)
}

func (s *workspaceStatistics) replaceRequest(request statisticsRequest, closeStream bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.request = request
	s.generation++
	s.closed = closeStream
	if s.cancelRead != nil {
		s.cancelRead()
	}
	s.subscription.SetStatisticsFrame("", nil, 0)
	s.feed.watch(s.wake, request.ID != 0)
	if request.ID != 0 {
		wakeStatistics(s.wake)
	}
}

func (s *workspaceStatistics) run(ctx context.Context) {
	var stored *storage.StatisticsView
	var lastStorageRevision, storedGeneration, storageVersion uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
		s.mu.Lock()
		request, generation := s.request, s.generation
		if request.ID == 0 {
			s.mu.Unlock()
			stored = nil
			continue
		}
		readCtx, cancel := context.WithTimeout(ctx, statisticsReadBudget)
		s.cancelRead = cancel
		s.mu.Unlock()

		revision := s.feed.revision()
		if s.feed.storage != nil && (stored == nil || generation != storedGeneration || revision != lastStorageRevision) {
			if view, err := s.feed.storage.StatisticsView(readCtx); err == nil {
				stored, lastStorageRevision, storedGeneration = &view, revision, generation
				storageVersion++
			}
		}
		data, err := s.feed.source.Statistics(readCtx, s.owner, request.Sandbox, request.Range)
		cancel()
		message := statisticsMessage{Type: "statistics.snapshot", RequestID: request.ID, Data: &data}
		if err != nil {
			message = statisticsMessage{Type: "statistics.error", RequestID: request.ID, Reason: "unavailable"}
		}
		var sentStorage uint64
		if stored != nil && s.writtenStorage.Load() != storageVersion {
			message.Storage, sentStorage = stored, storageVersion
		}
		payload, marshalErr := json.Marshal(message)
		if marshalErr != nil || len(payload) > statisticsFrameLimit {
			message = statisticsMessage{Type: "statistics.error", RequestID: request.ID, Reason: "snapshot_too_large"}
			payload, _ = json.Marshal(message)
			sentStorage = 0
		}

		s.mu.Lock()
		if generation == s.generation && ctx.Err() == nil {
			s.subscription.SetStatisticsFrame(message.Type, payload, sentStorage)
		}
		s.mu.Unlock()
	}
}
