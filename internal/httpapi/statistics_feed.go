package httpapi

import (
	"context"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/storage"
)

const (
	statisticsPollPeriod = 7 * time.Second
	statisticsReadBudget = 5 * time.Second
	statisticsFrameLimit = 7 << 18
)

type statisticsSource interface {
	Statistics(context.Context, string, string, resources.Range) (resources.Statistics, error)
	Readings(context.Context, string) (resources.Readings, error)
	Saved() <-chan struct{}
	DiskVersion(context.Context) ([2]time.Time, error)
}

type statisticsStorage interface {
	StatisticsView(context.Context) (storage.StatisticsView, error)
	StatisticsVersion(context.Context) (storage.StatisticsVersion, error)
}

// statisticsFeed fans out live invalidations. The worker writes to Mongo, so
// one shared indexed check observes its changes while there is an audience.
type statisticsFeed struct {
	source  statisticsSource
	storage statisticsStorage

	mu              sync.Mutex
	listeners       map[chan struct{}]struct{}
	storageRevision uint64
}

func newStatisticsFeed(ctx context.Context, source statisticsSource, disk statisticsStorage) *statisticsFeed {
	feed := &statisticsFeed{source: source, storage: disk, listeners: make(map[chan struct{}]struct{})}
	go feed.run(ctx)
	return feed
}

func (f *statisticsFeed) run(ctx context.Context) {
	ticker := time.NewTicker(statisticsPollPeriod)
	defer ticker.Stop()
	var lastDisk [2]time.Time
	var lastStorage storage.StatisticsVersion
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.source.Saved():
			f.publish(false)
		case <-ticker.C:
			if !f.active() {
				continue
			}
			checkCtx, cancel := context.WithTimeout(ctx, statisticsReadBudget)
			disk, diskErr := f.source.DiskVersion(checkCtx)
			diskChanged := diskErr == nil && disk != lastDisk
			if diskChanged {
				lastDisk = disk
			}
			storageChanged := false
			if f.storage != nil {
				latest, err := f.storage.StatisticsVersion(checkCtx)
				storageChanged = err == nil && latest != lastStorage
				if storageChanged {
					lastStorage = latest
				}
			}
			cancel()
			if diskChanged || storageChanged {
				f.publish(storageChanged)
			}
		}
	}
}

func (f *statisticsFeed) active() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.listeners) > 0
}

func (f *statisticsFeed) watch(wake chan struct{}, active bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if active {
		f.listeners[wake] = struct{}{}
	} else {
		delete(f.listeners, wake)
	}
}

func (f *statisticsFeed) revision() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.storageRevision
}

func (f *statisticsFeed) publish(storageChanged bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if storageChanged {
		f.storageRevision++
	}
	for wake := range f.listeners {
		wakeStatistics(wake)
	}
}

func wakeStatistics(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}
