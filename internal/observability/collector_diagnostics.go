package observability

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (c *Collector) observeCollection(ctx context.Context, sandbox appRuntime.Sandbox, started time.Time, err error) {
	c.failureMu.Lock()
	previous, hadFailure := c.failures[sandbox.ContainerID]
	now := c.now()
	signature := ""
	if err != nil {
		signature = diagnostics.ErrorSignature(err)
	}
	if err != nil && previous.reason == signature && now.Sub(previous.at) < time.Minute {
		previous.suppressed++
		c.failures[sandbox.ContainerID] = previous
		c.failureMu.Unlock()
		return
	}
	if err == nil {
		delete(c.failures, sandbox.ContainerID)
	} else {
		if len(c.failures) >= 512 {
			clear(c.failures)
		}
		c.failures[sandbox.ContainerID] = collectorFailure{reason: signature, at: now}
	}
	c.failureMu.Unlock()
	if err == nil && !hadFailure {
		return
	}
	attrs := []slog.Attr{slog.String("event", "runtime_diagnostics_unavailable"), slog.String("collection_type", "runtime_diagnostics"), slog.String("sandbox_id", diagnostics.ID(sandbox.SessionID)), slog.String("container_id", diagnostics.ID(sandbox.ContainerID)), slog.String("runtime_incarnation", diagnostics.ID(sandbox.RuntimeIncarnation)), slog.String("image_id", diagnostics.ID(sandbox.ImageID)), slog.String("runtime_contract", diagnostics.ID(sandbox.RuntimeContract)), slog.Int64("duration_ms", time.Since(started).Milliseconds()), slog.Int64("budget_ms", c.runtimeTimeout.Milliseconds()), slog.Uint64("suppressed_count", previous.suppressed), slog.Time("observed_at", now)}
	outcome, level := "recovered", slog.LevelInfo
	if err != nil {
		outcome = "unavailable"
		level = slog.LevelWarn
		attrs = append(attrs, diagnostics.ErrorAttrs(err)...)
		if ctx.Err() == nil {
			attrs = append(attrs, slog.String("cancellation_source", map[bool]string{true: "collection_deadline", false: "transport_or_protocol"}[errors.Is(err, context.DeadlineExceeded)]))
		} else {
			attrs = append(attrs, diagnostics.ContextAttrs(ctx, started)...)
		}
	}
	attrs = append(attrs, slog.String("outcome", outcome))
	c.logger.LogAttrs(ctx, level, "Runtime diagnostics availability", attrs...)
}

func (c *Collector) observeInventory(ctx context.Context, started time.Time, err error) {
	signature := "recovered"
	if err != nil {
		signature = diagnostics.ErrorSignature(err)
	}
	emit, count, previous := c.inventoryWindow.Allow("inventory", signature)
	if !emit || (err == nil && (previous == "" || previous == "recovered")) || ctx.Err() != nil {
		return
	}
	attrs := []slog.Attr{slog.String("event", "runtime_inventory_collection"), slog.String("collection_type", "inventory"), slog.Int64("duration_ms", time.Since(started).Milliseconds()), slog.Int64("budget_ms", c.inventoryTimeout.Milliseconds()), slog.Uint64("suppressed_count", count)}
	level, outcome := slog.LevelInfo, "recovered"
	if err != nil {
		level, outcome = slog.LevelWarn, "failed"
		attrs = append(attrs, diagnostics.ErrorAttrs(err)...)
	}
	attrs = append(attrs, slog.String("outcome", outcome))
	c.logger.LogAttrs(ctx, level, "collect runtime diagnostics", attrs...)
}
