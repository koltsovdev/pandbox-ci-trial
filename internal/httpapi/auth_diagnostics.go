package httpapi

import "log/slog"

func authTransitionDiagnosticAttrs(input browserConnectionObservation) []slog.Attr {
	if input.Event != "auth_transition" {
		return nil
	}
	return []slog.Attr{
		slog.Int64("auth_transition_id", safeDiagnosticNumber(input.AuthTransitionID)),
		slog.Int64("auth_generation", safeDiagnosticNumber(input.AuthGeneration)),
		slog.Int64("auth_challenge_id", safeDiagnosticNumber(input.AuthChallengeID)),
		slog.String("auth_decision", enum(input.AuthDecision, "started", "deferred", "superseded", "rotated", "settled", "session_lost", "unavailable", "canceled", "requirement_observed", "challenge_started", "bootstrapping", "ready", "recheck_required", "verifying", "signed_out", "access_resumed", "read_resumed", "transport_resumed", "stale_suppressed", "verification_confirmed", "verification_rejected", "read_recovered")),
	}
}
