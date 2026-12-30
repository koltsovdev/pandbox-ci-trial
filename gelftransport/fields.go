package gelftransport

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gelf "gopkg.in/Graylog2/go-gelf.v2/gelf"
)

const (
	fieldWarningInterval = time.Minute
	maxWarnedFields      = 128
	fieldWarningKeyBytes = 64
)

var numberedSegment = regexp.MustCompile(`[_.][0-9]+([_.]|$)`)

// FieldGuard checks wire fields after a product has normalized and enriched them.
type FieldGuard struct {
	registry map[string]string
	warn     func(string, uint64)
	dropped  atomic.Uint64
	mu       sync.Mutex
	resetAt  time.Time
	warned   map[string]struct{}
}

// NewFieldGuard loads a registry embedded in the product binary.
func NewFieldGuard(registry []byte, warn func(string, uint64)) *FieldGuard {
	guard := &FieldGuard{warn: warn, warned: make(map[string]struct{})}
	if err := json.Unmarshal(registry, &guard.registry); err != nil || len(guard.registry) == 0 {
		panic("invalid embedded GELF field registry")
	}
	return guard
}

func (g *FieldGuard) Dropped() uint64 { return g.dropped.Load() }

func (g *FieldGuard) FilterMessage(message *gelf.Message) {
	if len(message.RawExtra) > 0 {
		var raw map[string]any
		if err := json.Unmarshal(message.RawExtra, &raw); err != nil {
			g.reject("invalid_raw_extra")
			raw = nil
		}
		if message.Extra == nil {
			message.Extra = make(map[string]any)
		}
		for key, value := range raw {
			message.Extra[key] = value
		}
		message.RawExtra = nil
	}
	g.filter(message.Extra, false)
}

func (g *FieldGuard) filter(fields map[string]any, includesEnvelope bool) {
	for key, value := range fields {
		kind := g.registry[key]
		if !strings.HasPrefix(key, "_") {
			kind = ""
			if includesEnvelope {
				kind = envelopeKind(key)
			}
		}
		if kind != "" && !strings.HasPrefix(key, "_gl2_") && !numberedSegment.MatchString(key) && kind == wireKind(value) {
			continue
		}
		delete(fields, key)
		g.reject(key)
	}
}

func (g *FieldGuard) reject(key string) {
	count := g.dropped.Add(1)
	key = key[:min(len(key), fieldWarningKeyBytes)]
	if g.warn != nil && g.shouldWarn(key, time.Now()) {
		g.warn(key, count)
	}
}

func (g *FieldGuard) shouldWarn(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !now.Before(g.resetAt) {
		clear(g.warned)
		g.resetAt = now.Add(fieldWarningInterval)
	}
	if _, seen := g.warned[key]; seen || len(g.warned) >= maxWarnedFields {
		return false
	}
	g.warned[strings.Clone(key)] = struct{}{}
	return true
}

func envelopeKind(key string) string {
	switch key {
	case "version", "host", "short_message", "full_message", "facility":
		return "string"
	case "level", "timestamp":
		return "number"
	default:
		return ""
	}
}

func wireKind(value any) string {
	switch n := value.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case int, int64, uint64:
		return "number"
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return ""
		}
		return "number"
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	switch encoded[0] {
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case '[':
		return "array"
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return "number"
	default:
		return ""
	}
}
