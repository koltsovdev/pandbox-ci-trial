package feedopen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// Browser labels are untrusted. Never use a URL, resource name or arbitrary
// browser string as an Influx tag.
var apiGroups = []string{"auth", "sessions", "terminals", "repositories", "integrations", "tools", "profiles", "conversations", "history", "questions", "limits", "updates", "settings", "voice", "diagnostics", "other"}

const maxBrowserSamples = 96

type BrowserSample struct {
	Group   string `json:"group"`
	Outcome string `json:"outcome"`
	Total   *int64 `json:"total_ms,omitempty"`
	First   *int64 `json:"first_ms,omitempty"`
	Bytes   *int64 `json:"bytes,omitempty"`
}

func (p BrowserSample) valid() bool {
	if p.Group == "workspace" || p.Group == "events" {
		return p.Outcome == "disconnect" && p.Total == nil && p.First == nil && p.Bytes == nil
	}
	if p.Total == nil || *p.Total < 0 || *p.Total > 3_600_000 || p.First != nil && (*p.First < 0 || *p.First > *p.Total) || p.Bytes != nil && (*p.Bytes < 0 || *p.Bytes > 1<<40) {
		return false
	}
	switch p.Group {
	case "ready":
		return p.Outcome == "ready" && p.First == nil && p.Bytes == nil
	case "document", "main":
		return p.Outcome == "network" || p.Outcome == "cache" || p.Outcome == "unknown"
	default:
		return slices.Contains(apiGroups, p.Group) && slices.Contains([]string{"1xx", "2xx", "3xx", "4xx", "5xx", "unknown"}, p.Outcome)
	}
}

func DecodeBrowser(raw []json.RawMessage) []BrowserSample {
	var samples []BrowserSample
	for _, item := range raw[:min(len(raw), maxBrowserSamples)] {
		var p BrowserSample
		if strictDecode(item, &p) == nil && p.valid() {
			samples = append(samples, p)
		}
	}
	return samples
}

func (s *Influx) browserLines(body *bytes.Buffer, batch Batch) {
	for _, p := range batch.Browser {
		fmt.Fprintf(body, "pandbox_browser,group=%s,outcome=%s count=1i", p.Group, p.Outcome)
		if p.Total != nil {
			fmt.Fprintf(body, ",total_ms=%di", *p.Total)
		}
		if p.First != nil {
			fmt.Fprintf(body, ",first_ms=%di", *p.First)
		}
		if p.Bytes != nil {
			fmt.Fprintf(body, ",bytes=%di", *p.Bytes)
		}
		fmt.Fprintf(body, " %d\n", s.stamp())
	}
	if len(batch.Browser) > 0 || batch.BrowserDropped > 0 {
		fmt.Fprintf(body, "pandbox_browser_delivery sent=%di,dropped=%di %d\n", len(batch.Browser), batch.BrowserDropped, s.stamp())
	}
}
