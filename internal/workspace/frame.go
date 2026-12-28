package workspace

import (
	"encoding/json"
	"strings"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

// Frame keeps encoding metadata with the immutable payload. Completed writes
// can count their bytes and categories without decoding business data again.
type Frame struct {
	Payload                  []byte
	Type                     string
	Kind                     string
	StatisticsStorageVersion uint64
	trafficType              string
	trafficKind              string
	audience                 audience
	// mobileClock marks a mobile heartbeat whose time and freshness are
	// encoded when it leaves the queue, as close to the write as possible.
	mobileClock bool
}

func (f Frame) WithStatisticsCapability() Frame {
	var message Message
	if f.Type != "heartbeat" || json.Unmarshal(f.Payload, &message) != nil {
		return f
	}
	message.Capabilities = map[string]bool{"statistics": true}
	return encodeFrame(message)
}

func encodeFrame(message Message) Frame {
	payload, _ := json.Marshal(message)
	return Frame{Payload: payload, Type: message.Type, Kind: message.Kind, audience: audienceWeb, trafficType: frameTrafficType(message.Type), trafficKind: frameTrafficKind(message.Kind)}
}

func frameTrafficType(frameType string) string {
	switch frameType {
	case "resource.upsert", "resource.remove", "source.health", "heartbeat", "statistics.snapshot", "statistics.error":
		return strings.ReplaceAll(frameType, ".", "_")
	default:
		return "snapshot"
	}
}

func frameTrafficKind(kind string) string {
	switch kind {
	case "session", "terminal", "environment_profile", "preparation", "pid_sample", "integrations":
		return kind
	default:
		return ""
	}
}

func (s *Subscription) ObserveFrameWrite(frame Frame, bytes int) {
	s.ObserveWrite(bytes)
	countFrameTraffic("", bytes)
	countFrameTraffic("_"+frame.trafficType, bytes)
	if frame.trafficKind != "" {
		countFrameTraffic("_kind_"+frame.trafficKind, bytes)
	}
}

func countFrameTraffic(suffix string, bytes int) {
	frames, size := "frames"+suffix, "bytes"+suffix
	if suffix == "" {
		frames, size = "frames_sent", "bytes_sent"
	}
	diagnostics.CountTraffic("workspace_stream_stats", frames, 1)
	diagnostics.CountTraffic("workspace_stream_stats", size, int64(bytes))
}
