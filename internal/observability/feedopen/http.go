package feedopen

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"
)

type route struct {
	group  string
	status int
}

type httpMinute struct {
	mu     sync.Mutex
	groups map[route]*summary
}

type summary struct {
	count, bytes, largest       int64
	over250, over1000, over3000 int64
	firstMax, totalMax          time.Duration
	first, total                []time.Duration
}

const percentileSamples = 512

// RecordHTTP samples only the percentiles. Every completed response contributes
// to the slow counts, bytes and maxima, even when the reservoir is full.
func (s *Influx) RecordHTTP(group string, status int, first, total time.Duration, size int64) {
	if !slices.Contains(apiGroups, group) && !stream(group) && group != "page" && group != "assets" && group != "probes" {
		group = "other"
	}
	key := route{group, status / 100}
	if key.status < 1 || key.status > 5 {
		key.status = 0
	}
	m := &s.http
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.groups == nil {
		m.groups = make(map[route]*summary)
	}
	h := m.groups[key]
	if h == nil {
		h = &summary{}
		m.groups[key] = h
	}
	h.count++
	h.bytes += size
	h.largest = max(h.largest, size)
	h.firstMax = max(h.firstMax, first)
	h.totalMax = max(h.totalMax, total)
	if total > 250*time.Millisecond {
		h.over250++
	}
	if total > time.Second {
		h.over1000++
	}
	if total > 3*time.Second {
		h.over3000++
	}
	if len(h.first) < percentileSamples {
		h.first = append(h.first, first)
		h.total = append(h.total, total)
	} else if i := rand.Int64N(h.count); i < percentileSamples {
		h.first[i], h.total[i] = first, total
	}
}

func stream(group string) bool {
	switch group {
	case "workspace", "attach", "events", "execution":
		return true
	}
	return false
}

// FlushHTTP runs on the Influx writer. Swap the counters before sorting or
// writing so no HTTP handler waits for the network.
func (s *Influx) FlushHTTP(ctx context.Context) {
	if body := s.httpLines(); len(body) > 0 {
		s.writeLines(ctx, body)
	}
}

func (s *Influx) httpLines() []byte {
	s.http.mu.Lock()
	groups := s.http.groups
	s.http.groups = nil
	s.http.mu.Unlock()
	var body bytes.Buffer
	for key, h := range groups {
		measurement := "pandbox_http"
		if stream(key.group) {
			measurement = "pandbox_stream"
		}
		fmt.Fprintf(&body, "%s,group=%s,outcome=%dxx count=%di,bytes_sum=%di,bytes_max=%di,over_250_ms=%di,over_1000_ms=%di,over_3000_ms=%di",
			measurement, key.group, key.status, h.count, h.bytes, h.largest, h.over250, h.over1000, h.over3000)
		writeTimings(&body, "first", h.first, h.firstMax)
		writeTimings(&body, "total", h.total, h.totalMax)
		fmt.Fprintf(&body, " %d\n", s.stamp())
	}
	return body.Bytes()
}

func writeTimings(body *bytes.Buffer, name string, values []time.Duration, maximum time.Duration) {
	slices.Sort(values)
	// Nearest rank, including a minute with only one response.
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	fmt.Fprintf(body, ",%s_ms_p50=%.3f,%s_ms_p90=%.3f,%s_ms_max=%.3f", name, ms(values[(len(values)-1)/2]), name, ms(values[(9*len(values)-1)/10]), name, ms(maximum))
}
