package httpapi

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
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

	mu        sync.Mutex
	listeners map[chan struct{}]struct{}
	// Serialize the first reading after a gap with the regular checks
	// without blocking subscriptions or readers of the last revision.
	storageMu       sync.Mutex
	storageVersion  storage.StatisticsVersion
	storageFailed   bool
	storageRevision atomic.Uint64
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
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.source.Saved():
			f.publish(nil)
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
			storageChanged := f.checkStorage(checkCtx, nil)
			cancel()
			if diskChanged && !storageChanged {
				f.publish(nil)
			}
		}
	}
}

// checkStorage keeps the last successful version even while nobody watches.
// The first successful check establishes a revision even for an empty disk.
// It returns true when it has notified all listeners except the caller.
func (f *statisticsFeed) checkStorage(ctx context.Context, except chan struct{}) bool {
	if f.storage == nil {
		return false
	}
	f.storageMu.Lock()
	defer f.storageMu.Unlock()
	version, err := f.storage.StatisticsVersion(ctx)
	if err != nil {
		if !f.storageFailed {
			slog.Warn("The state of the disk breakdown could not be read", "event", "resource_readings", "outcome", "partial", "error", err)
			f.storageFailed = true
		}
		return false
	}
	f.storageFailed = false
	if f.revision() != 0 && version == f.storageVersion {
		return false
	}
	f.storageVersion = version
	f.storageRevision.Add(1)
	f.publish(except)
	return true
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
	return f.storageRevision.Load()
}

func (f *statisticsFeed) publish(except chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for wake := range f.listeners {
		if wake != except {
			wakeStatistics(wake)
		}
	}
}

func wakeStatistics(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}
