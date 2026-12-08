package observability

import (
	"log/slog"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	serviceLogTailLimit = 5
	serviceTextLimit    = 512
)

// serviceAttrs projects a service readiness diagnosis onto the audit event.
// The runtime that read the container redacts the text; this log boundary
// still keeps every value one bounded line and the tail a few lines long.
func serviceAttrs(service *session.ServiceObservation) []slog.Attr {
	if service == nil {
		return nil
	}
	diagnosis := service.Diagnosis
	attrs := []slog.Attr{
		slog.String("service_id", diagnostics.ID(service.ID)), slog.String("service_image", diagnostics.ID(service.Image)),
		slog.String("service_version", diagnostics.ID(service.Version)), slog.String("service_mode", diagnostics.ID(service.Mode)),
		slog.String("service_diagnosis_error", diagnostics.ID(service.DiagnosisError)),
		slog.String("container_state", diagnostics.ID(diagnosis.ContainerState)), slog.Int("container_restart_count", max(diagnosis.RestartCount, 0)),
		slog.Bool("container_oom_killed", diagnosis.OOMKilled), slog.String("readiness_output", serviceText(diagnosis.ReadinessOutput)),
		slog.String("container_log_tail", serviceLogTail(diagnosis.LogTail)),
	}
	if diagnosis.ExitCode != nil {
		attrs = append(attrs, slog.Int("container_exit_code", *diagnosis.ExitCode))
	}
	if diagnosis.ReadinessExit != nil {
		attrs = append(attrs, slog.Int("readiness_exit_code", *diagnosis.ReadinessExit))
	}
	return attrs
}

func serviceLogTail(lines []string) string {
	if len(lines) > serviceLogTailLimit {
		lines = lines[len(lines)-serviceLogTailLimit:]
	}
	bounded := make([]string, 0, len(lines))
	for _, line := range lines {
		if value := serviceText(line); value != "" {
			bounded = append(bounded, value)
		}
	}
	return strings.Join(bounded, "\n")
}

// serviceText is one line without control characters, at most
// serviceTextLimit bytes, cut on a rune boundary.
func serviceText(value string) string {
	value = strings.Join(strings.FieldsFunc(value, func(r rune) bool { return unicode.IsControl(r) || r == utf8.RuneError }), " ")
	if len(value) <= serviceTextLimit {
		return value
	}
	cut := serviceTextLimit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}
