package sessionrecap

import (
	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/recap"
)

func (report historyReadReport) emptyOutcome() string {
	for _, status := range report.participants {
		if status.Outcome == "insufficient_window" {
			return status.Outcome
		}
	}
	return recapNoHistory
}

func (report historyReadReport) fields(room *recap.ConversationSource) []any {
	var fields []any
	for _, kind := range agents.Kinds() {
		read, ok := report.providers[kind]
		if !ok {
			continue
		}
		fields = append(fields, kind+"_read_outcome", read.outcome, kind+"_read_ms", read.duration.Milliseconds())
		if t := read.runner; t != nil {
			fields = append(fields, kind+"_identity_inspect_ms", t.IdentityInspect.Milliseconds(),
				kind+"_inspect_ms", t.Inspect.Milliseconds(), kind+"_exec_create_ms", t.ExecCreate.Milliseconds(),
				kind+"_exec_attach_ms", t.ExecAttach.Milliseconds(), kind+"_stream_ms", t.Stream.Milliseconds(),
				kind+"_exec_status_ms", t.ExecStatus.Milliseconds())
		}
		if read.helper != nil {
			fields = append(fields, kind+"_history_size", historySizeBucket(read.helper.LargestFileBytes),
				kind+"_history_bytes_read", max(0, read.helper.BytesRead))
		}
	}
	if room == nil || room.ID == "" {
		return fields
	}
	for _, participant := range []struct {
		role  string
		agent recap.AgentSource
	}{{"primary", room.Primary}, {"peer", room.Peer}} {
		if participant.agent.Kind == "" {
			continue
		}
		outcome := "unreported"
		thread := nativeRecapThread(participant.agent)
		status := report.participants[thread]
		if thread == "" {
			outcome = "unbound"
		} else if read, ok := report.providers[participant.agent.Kind]; ok && read.outcome != "read" {
			outcome = read.outcome
		} else {
			switch status.Outcome {
			case "accepted", "no_visible_history", "file_rejected", "not_found", "permission_denied",
				"read_failed", "insufficient_window", "short_read", "source_changed":
				outcome = status.Outcome
			}
		}
		fields = append(fields, participant.role+"_history_outcome", outcome, participant.role+"_history_file_matched", status.Matched)
	}
	return fields
}

func historySizeBucket(size int64) string {
	const mib = 1 << 20
	switch {
	case size <= 0:
		return "none"
	case size < mib:
		return "under_1_mib"
	case size < 16*mib:
		return "1_to_16_mib"
	case size < 64*mib:
		return "16_to_64_mib"
	case size < 128*mib:
		return "64_to_128_mib"
	default:
		return "128_mib_or_more"
	}
}
