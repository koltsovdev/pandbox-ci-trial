package httpapi

import "log/slog"

// safeDiagnosticNumber keeps decoded integers from 0 through 2^53-1 and logs
// other int64 values as zero. The decoder already rejects fractions and
// values outside int64.
func safeDiagnosticNumber(value int64) int64 {
	const maxBrowserInteger = 1<<53 - 1
	if value < 0 || value > maxBrowserInteger {
		return 0
	}
	return value
}

func historySettledDiagnosticAttrs(input browserConnectionObservation) []slog.Attr {
	if input.Event != "history_settled" {
		return nil
	}
	return []slog.Attr{
		slog.String("conversation_id", safeResourceID(input.ConversationID)),
		slog.Int64("history_pages", safeDiagnosticNumber(input.HistoryPages)),
		slog.Int64("history_posts", safeDiagnosticNumber(input.HistoryPosts)),
		slog.Int64("history_before", safeDiagnosticNumber(input.HistoryBefore)),
		slog.Int64("history_floor", safeDiagnosticNumber(input.HistoryFloor)),
		slog.Bool("history_older", input.HistoryOlder),
		slog.Bool("history_fills", input.HistoryFills),
		slog.Bool("history_button", input.HistoryButton),
		slog.Bool("history_first_continuation", input.HistoryFirstContinuation),
		slog.String("history_reason", enum(input.HistoryReason, browserHistoryReasons...)),
	}
}
