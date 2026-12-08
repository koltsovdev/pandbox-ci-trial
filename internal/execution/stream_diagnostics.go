package execution

import "context"

type streamPurposeKey struct{}

// WithStreamPurpose accepts a closed metadata vocabulary, never a caller label.
func WithStreamPurpose(ctx context.Context, purpose string) context.Context {
	switch purpose {
	case "api_stream", "legacy_delivery", "recap_binding", "browser_output":
	default:
		purpose = "unspecified"
	}
	return context.WithValue(ctx, streamPurposeKey{}, purpose)
}
func streamPurpose(ctx context.Context) string {
	if s, ok := ctx.Value(streamPurposeKey{}).(string); ok {
		return s
	}
	return "unspecified"
}
