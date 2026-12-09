package session

import (
	"context"
	"time"
)

func (c *Controller) pump() {
	defer c.wg.Done()
	ticker := time.NewTicker(c.config.ScanEvery)
	defer ticker.Stop()
	// Durable retries use the same indexed scan at boot and on each tick.
	c.scanDue()
	var startupIDs []string
	for {
		var inventory <-chan []string
		var space <-chan struct{}
		if len(startupIDs) == 0 {
			inventory = c.startupInventory
		} else {
			space = c.queueSpace
		}
		select {
		case <-c.ctx.Done():
			return
		case id := <-c.notify:
			c.addIfRoom(id)
		case startupIDs = <-inventory:
			startupIDs = c.admitStartup(startupIDs)
		case <-space:
			startupIDs = c.admitStartup(startupIDs)
		case <-ticker.C:
			c.scanDue()
		}
	}
}

func (c *Controller) reconcileStartup(ctx context.Context, records []Record) error {
	ids := make([]string, 0, len(records))
	for _, record := range records {
		if record.ID != "" {
			ids = append(ids, record.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// The one startup snapshot can be handed off while the pump is scanning.
	// Once accepted, the controller owns it independently of the caller.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return c.ctx.Err()
	case c.startupInventory <- ids:
		return nil
	}
}

func (c *Controller) admitStartup(ids []string) []string {
	for i, id := range ids {
		if c.ctx.Err() != nil {
			return nil
		}
		if !c.addIfRoom(id) {
			return ids[i:]
		}
	}
	return nil
}

func (c *Controller) addIfRoom(id string) bool {
	if id == "" || c.queue.Len() >= c.config.QueueItems {
		return false
	}
	c.queue.Add(id)
	return true
}

func (c *Controller) scanDue() {
	for c.queue.Len() < c.config.QueueItems {
		available := c.config.QueueItems - c.queue.Len()
		limit := min(c.config.ScanPage, available)
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		rows, err := c.repository.ListDueSessionIDs(ctx, c.now().UTC(), c.scanAfter, limit)
		cancel()
		if err != nil {
			c.logger.Error("scan due session lifecycles", "error", err)
			return
		}
		if len(rows) == 0 {
			// A complete traversal is the only place the cursor wraps. This
			// prevents a hot first page from starving later durable intents.
			c.scanAfter = LifecycleCursor{}
			return
		}
		for _, row := range rows {
			c.addIfRoom(row.ID)
			c.scanAfter = LifecycleCursor{NextAttemptAt: row.NextAttemptAt, ID: row.ID}
		}
		if len(rows) < limit {
			c.scanAfter = LifecycleCursor{}
			return
		}
		select {
		case <-c.ctx.Done():
			return
		case id := <-c.notify:
			c.addIfRoom(id)
		default:
		}
	}
}
