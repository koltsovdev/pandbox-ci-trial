package tools

import (
	"context"
	"time"
)

// Hooks for the tools_test service image tests. They drive the real Docker
// runtime, which imports this package, so they cannot live inside it.

// NewServiceImageWorker returns a Worker that runs only the service image
// prefetch with the given resolver.
func NewServiceImageWorker(repository WorkerRepository, images ServiceImageResolver, now func() time.Time) *Worker {
	return &Worker{repository: repository, id: "worker-current", now: now,
		config: WorkerConfig{UnitVolumes: true, ServiceImages: images, Service: ServiceConfig{Platform: "linux/amd64"}}}
}

func (w *Worker) PrefetchServiceImages(ctx context.Context) { w.prefetchServiceImages(ctx) }
