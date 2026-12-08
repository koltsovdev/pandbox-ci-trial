package mongodb

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/session"
)

type recapHeaderDispatch struct {
	cancel context.CancelFunc
}

// BeginRecapHeader confirms a queued summary and registers dispatch under the
// flag/save guard. Network I/O runs outside the guard with a cancelable scope.
func (s *Store) BeginRecapHeader(ctx context.Context, owner, id, expected string) (context.Context, func(), error) {
	unlock := s.lockRecap(id)
	defer unlock()
	sandbox, err := s.SessionByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if sandbox.OwnerID != owner || !sandbox.IsHeadless() || sandbox.Status == session.StateDeleted {
		return nil, nil, session.ErrNotFound
	}
	summary := ""
	if value := sandbox.VisibleRecap(); value != nil {
		summary = value.Summary
	}
	if summary != expected {
		return nil, nil, nil
	}
	request, cancel := context.WithCancel(ctx)
	dispatch := &recapHeaderDispatch{cancel: cancel}
	value, _ := s.recaps.headers.LoadOrStore(id, make(map[*recapHeaderDispatch]struct{}))
	active := value.(map[*recapHeaderDispatch]struct{})
	active[dispatch] = struct{}{}
	return request, func() {
		cancel()
		unlock := s.lockRecap(id)
		defer unlock()
		if value, ok := s.recaps.headers.Load(id); ok {
			active := value.(map[*recapHeaderDispatch]struct{})
			delete(active, dispatch)
			if len(active) == 0 {
				s.recaps.headers.Delete(id)
			}
		}
	}, nil
}

// Called with the sandbox's recap guard held.
func (s *Store) cancelRecapHeaders(id string) {
	if value, ok := s.recaps.headers.LoadAndDelete(id); ok {
		for dispatch := range value.(map[*recapHeaderDispatch]struct{}) {
			dispatch.cancel()
		}
	}
}
