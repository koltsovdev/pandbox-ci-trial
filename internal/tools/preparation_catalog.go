package tools

import "context"

type PreparationStatusReader interface {
	PreparationStatus(context.Context) (PreparationStatus, error)
}

// Configured catalogs must be shared with the profile resolver, including its
// platform and custom discovery endpoints. Older repositories retain their API.
func ReadPreparationStatus(ctx context.Context, reader PreparationStatusReader, config ServiceConfig) (PreparationStatus, error) {
	if configured, ok := reader.(interface {
		PreparationStatusForCatalog(context.Context, ServiceConfig) (PreparationStatus, error)
	}); ok {
		return configured.PreparationStatusForCatalog(ctx, config)
	}
	return reader.PreparationStatus(ctx)
}
