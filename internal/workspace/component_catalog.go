package workspace

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/tools"
)

const (
	mobileKindCatalog = "component_catalog"
	// catalogWatchLimit bounds the refreshes remembered at once; one more is
	// not remembered, and the app reads the versions itself.
	catalogWatchLimit = 32
	// catalogWatchGrace follows the refresh's own deadline: one failed
	// attempt may move the work past it.
	catalogWatchGrace = tools.CatalogRequestBudget
)

// CatalogName is a component as the client named it.
type CatalogName struct{ Kind, ID string }

// CatalogSource reads how far the named catalogs are. A catalog that does not
// exist is absent from the answer.
type CatalogSource interface {
	ComponentCatalogStates(context.Context, []CatalogName) (map[CatalogName]tools.ComponentCatalogState, error)
}

type catalogWatchKey struct {
	ownerID string
	name    CatalogName
}

type catalogWatch struct {
	state tools.ComponentCatalogState
	until time.Time
}

type mobileCatalogData struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	Phase    string `json:"phase"`
}

func (mobileCatalogData) mobileData() {}

// catalogSignal tells a device to read the component's versions again. It
// never appears in a snapshot.
func catalogSignal(name CatalogName, state tools.ComponentCatalogState) (mobileResource, bool) {
	id, ok := mobileview.ResourceID(name.Kind + ":" + name.ID)
	return mobileResource{kind: mobileKindCatalog, id: id, data: mobileCatalogData{Kind: name.Kind, ID: name.ID,
		Revision: state.Revision, Phase: mobileview.Code(state.Phase)}}, ok
}

func catalogRefreshing(phase string) bool {
	return phase == tools.CatalogQueued || phase == tools.CatalogRunning || phase == tools.CatalogRetryWait
}

// WatchComponentCatalog remembers an accepted refresh until it ends, so the
// owner's devices hear about it. The tool worker is another process and tells
// this one nothing: the activity tick reads the remembered catalogs.
func (m *Manager) WatchComponentCatalog(ownerID string, name CatalogName, state tools.ComponentCatalogState, deadline time.Time) {
	if _, ok := m.source.(CatalogSource); !ok || !catalogRefreshing(state.Phase) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := catalogWatchKey{ownerID, name}
	// A new entry every time: a read already in flight belongs to the old one.
	watch := &catalogWatch{until: deadline.Add(catalogWatchGrace)}
	if old := m.catalogs[key]; old != nil {
		watch.state = old.state
	} else if len(m.catalogs) >= catalogWatchLimit {
		return
	}
	m.catalogs[key] = watch
	m.catalogStateLocked(key, watch, state)
}

// catalogStateLocked announces a state that differs from the last one.
func (m *Manager) catalogStateLocked(key catalogWatchKey, watch *catalogWatch, state tools.ComponentCatalogState) {
	if watch.state == state {
		return
	}
	watch.state = state
	owner := m.owners[key.ownerID]
	signal, ok := catalogSignal(key.name, state)
	if owner == nil || !ok {
		return
	}
	m.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) { return encodeMobileUpsert(sequence, signal) })
}

// startCatalogsLocked reads the remembered catalogs of the owners with a
// device stream, all in one read. Without a refresh or a device it reads
// nothing.
func (m *Manager) startCatalogsLocked() {
	source, ok := m.source.(CatalogSource)
	if !ok || m.catalogsReading || m.closed || m.ctx.Err() != nil {
		return
	}
	now := m.cfg.Now()
	var names []CatalogName
	watched := map[catalogWatchKey]*catalogWatch{}
	for key, watch := range m.catalogs {
		if !now.Before(watch.until) {
			delete(m.catalogs, key)
			continue
		}
		if owner := m.owners[key.ownerID]; owner != nil && owner.mobileClients > 0 {
			names = append(names, key.name)
			watched[key] = watch
		}
	}
	if len(names) == 0 {
		return
	}
	m.catalogsReading = true
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		m.observeSourceRead()
		states, err := source.ComponentCatalogStates(ctx, names)
		cancel()

		m.mu.Lock()
		defer m.mu.Unlock()
		m.catalogsReading = false
		if err != nil {
			return // the next tick reads again, until the watches end
		}
		for key, watch := range watched {
			state, found := states[key.name]
			// A refresh accepted during this read is newer than its answer.
			if !found || m.catalogs[key] != watch {
				continue
			}
			m.catalogStateLocked(key, watch, state)
			if !catalogRefreshing(state.Phase) {
				delete(m.catalogs, key)
			}
		}
	}()
}
