package gitlab

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"
)

const (
	projectMetadataTTL     = 30 * time.Second
	projectMetadataEntries = 256
)

type projectReadKey struct {
	owner      string
	credential [sha256.Size]byte
	id         int64
}

func projectKey(owner, token string, id int64) projectReadKey {
	return projectReadKey{owner: owner, credential: sha256.Sum256([]byte(token)), id: id}
}

type cachedProject struct {
	project   Project
	expiresAt time.Time
}

type projectRead struct {
	done    chan struct{}
	cancel  context.CancelFunc
	readers int
	project Project
	err     error
}

// The cache belongs to the Client, so its origin is immutable. Only
// successful authorized metadata is stored, keyed by owner and credential.
type projectReads struct {
	mu       sync.Mutex
	cache    map[projectReadKey]cachedProject
	inFlight map[projectReadKey]*projectRead
}

func (r *projectReads) read(ctx context.Context, key projectReadKey, cached bool, fetch func(context.Context) (Project, error)) (Project, error) {
	if err := ctx.Err(); err != nil {
		return Project{}, err
	}
	r.mu.Lock()
	if entry, ok := r.cache[key]; cached && ok && time.Now().Before(entry.expiresAt) {
		r.mu.Unlock()
		return cloneProject(entry.project), nil
	}
	call := r.inFlight[key]
	if call == nil {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
		call = &projectRead{done: make(chan struct{}), cancel: cancel}
		if r.inFlight == nil {
			r.inFlight = make(map[projectReadKey]*projectRead)
		}
		r.inFlight[key] = call
		go r.fetch(readCtx, key, call, fetch)
	}
	call.readers++
	r.mu.Unlock()
	select {
	case <-call.done:
		if err := ctx.Err(); err != nil {
			return Project{}, err
		}
		return cloneProject(call.project), call.err
	case <-ctx.Done():
		r.mu.Lock()
		call.readers--
		if call.readers == 0 && r.inFlight[key] == call {
			delete(r.inFlight, key)
			call.cancel()
		}
		r.mu.Unlock()
		return Project{}, ctx.Err()
	}
}

func (r *projectReads) fetch(ctx context.Context, key projectReadKey, call *projectRead, fetch func(context.Context) (Project, error)) {
	defer call.cancel()
	call.project, call.err = fetch(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inFlight[key] == call {
		delete(r.inFlight, key)
		switch {
		case call.err == nil:
			r.remember(key, call.project)
		case errors.Is(call.err, ErrAuthorizationRejected), errors.Is(call.err, ErrResourceNotFound), errors.Is(call.err, ErrProjectNotCloneable):
			delete(r.cache, key)
		}
	}
	close(call.done)
}

func (r *projectReads) remember(key projectReadKey, project Project) {
	if r.cache == nil {
		r.cache = make(map[projectReadKey]cachedProject)
	}
	if _, present := r.cache[key]; !present && len(r.cache) >= projectMetadataEntries {
		var oldestKey projectReadKey
		var oldest time.Time
		for cachedKey, entry := range r.cache {
			if oldest.IsZero() || entry.expiresAt.Before(oldest) {
				oldestKey, oldest = cachedKey, entry.expiresAt
			}
		}
		delete(r.cache, oldestKey)
	}
	r.cache[key] = cachedProject{project: project, expiresAt: time.Now().Add(projectMetadataTTL)}
}

func cloneProject(project Project) Project {
	if project.LastActivityAt != nil {
		lastActivity := *project.LastActivityAt
		project.LastActivityAt = &lastActivity
	}
	return project
}
