package integrationicons

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	agentImageReadTimeout     = time.Second
	agentImageRefreshInterval = time.Minute
)

type agentImageSlot struct {
	mu       sync.Mutex // orders storage writes, refreshes and snapshot replacement
	snapshot atomic.Pointer[agentImageSnapshot]
}

type agentImageSnapshot struct {
	image     Image
	confirmed bool
}

// AgentImage returns the public image and whether storage confirmed it.
// Callers must treat the image bytes as read-only.
func (l *Library) AgentImage(service string) (Image, bool) {
	if slot := l.agents[service]; slot != nil {
		if current := slot.snapshot.Load(); current != nil {
			return current.image, current.confirmed
		}
	}
	return l.Default(service), l.Store == nil
}

func (l *Library) AgentVersion(owner, service string) string {
	if owner != l.owner {
		return ""
	}
	icon, _ := l.AgentImage(service)
	return icon.Version
}

// RefreshAgentImages loads the snapshots at startup and on a fixed schedule.
// Public reads and Mattermost posts never trigger a storage refresh.
func (l *Library) RefreshAgentImages(ctx context.Context) {
	if l.Store == nil {
		return
	}
	for service, slot := range l.agents {
		if ctx.Err() != nil {
			return
		}
		l.refreshAgentImage(ctx, service, slot)
	}
}

func (l *Library) RunAgentImageRefresh(ctx context.Context) {
	if l.Store == nil {
		return
	}
	ticker := time.NewTicker(agentImageRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.RefreshAgentImages(ctx)
		}
	}
}

func (l *Library) refreshAgentImage(ctx context.Context, service string, slot *agentImageSlot) {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	readCtx, cancel := context.WithTimeout(ctx, agentImageReadTimeout)
	defer cancel()
	icon, err := l.Store.LoadIntegrationIcon(readCtx, l.owner, service)
	if err != nil {
		last, _ := l.AgentImage(service)
		slot.snapshot.Store(&agentImageSnapshot{image: last})
		return
	}
	if len(icon.PNG) == 0 {
		icon = l.Default(service)
	}
	slot.snapshot.Store(&agentImageSnapshot{image: icon, confirmed: true})
}

func (l *Library) Save(ctx context.Context, owner, service string, icon Image) error {
	return l.update(ctx, owner, service, icon, func() error {
		return l.Store.SaveIntegrationIcon(ctx, owner, service, icon)
	})
}

func (l *Library) Reset(ctx context.Context, owner, service string) error {
	return l.update(ctx, owner, service, l.Default(service), func() error {
		return l.Store.ResetIntegrationIcon(ctx, owner, service)
	})
}

func (l *Library) update(ctx context.Context, owner, service string, icon Image, write func() error) error {
	slot := l.agents[service]
	if owner != l.owner || slot == nil {
		return write()
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	slot.snapshot.Store(&agentImageSnapshot{image: icon, confirmed: true})
	return nil
}
