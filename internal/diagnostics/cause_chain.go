package diagnostics

import (
	"encoding/json"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	CauseChainField    = "cause_chain"
	CauseChainMaxBytes = 4 << 10
	maxCauseFields     = 32
	maxCauseAttrDepth  = 4
	maxCauseKeyBytes   = 128
	essentialCauseKeys = "error_type cause_code failure_operation failure_reason errno syscall duration_ms"
)

var essentialCauseKeySet = strings.Fields(essentialCauseKeys)

// PackedLogJSON is pre-encoded JSON bounded by the producing package. Log
// handlers write it as a string without applying the ordinary text limit.
type PackedLogJSON string

type causeChain struct {
	Causes    []map[string]any `json:"causes"`
	Truncated bool             `json:"truncated,omitempty"`
}

func encodeCauseChain(causes [][]slog.Attr, truncated bool) PackedLogJSON {
	chain := collectCauseChain(causes, truncated)
	encoded := chain.stripCauseDetails()
	return PackedLogJSON(chain.dropTrailingCauses(encoded))
}

func collectCauseChain(causes [][]slog.Attr, truncated bool) causeChain {
	chain := causeChain{Causes: make([]map[string]any, 0, len(causes)), Truncated: truncated}
	for _, cause := range causes {
		row := causeFields{values: make(map[string]any), remaining: maxCauseFields}
		row.collect("", cause, 0)
		chain.Causes = append(chain.Causes, row.values)
		chain.Truncated = chain.Truncated || row.truncated
	}
	return chain
}

func (chain *causeChain) stripCauseDetails() []byte {
	encoded, _ := json.Marshal(chain)
	// Retain classification and operation identity before additional detail.
	for i := len(chain.Causes) - 1; len(encoded) > CauseChainMaxBytes && i >= 0; i-- {
		for key := range chain.Causes[i] {
			if !slices.Contains(essentialCauseKeySet, key) {
				delete(chain.Causes[i], key)
			}
		}
		chain.Truncated = true
		encoded, _ = json.Marshal(chain)
	}
	return encoded
}

func (chain *causeChain) dropTrailingCauses(encoded []byte) []byte {
	for len(encoded) > CauseChainMaxBytes {
		chain.Causes = chain.Causes[:len(chain.Causes)-1]
		encoded, _ = json.Marshal(chain)
	}
	return encoded
}

type causeFields struct {
	values    map[string]any
	remaining int
	truncated bool
}

func (row *causeFields) collect(prefix string, attrs []slog.Attr, depth int) {
	for _, attr := range attrs {
		if row.remaining == 0 || depth == maxCauseAttrDepth {
			row.truncated = true
			return
		}
		row.remaining--
		key := prefix + attr.Key
		if len(key) > maxCauseKeyBytes {
			row.truncated = true
			continue
		}
		if SensitiveLogKey(key) {
			continue
		}
		value := attr.Value.Resolve()
		if value.Kind() == slog.KindGroup {
			childPrefix := prefix
			if attr.Key != "" {
				childPrefix = key + "_"
			}
			row.collect(childPrefix, value.Group(), depth+1)
		} else if attr.Key != "" {
			row.addScalar(key, value)
		}
	}
}

func (row *causeFields) addScalar(key string, value slog.Value) {
	switch value.Kind() {
	case slog.KindString:
		raw := value.String()
		if len(raw) > CauseChainMaxBytes {
			raw = strings.ToValidUTF8(raw[:CauseChainMaxBytes], "")
			row.truncated = true
		}
		row.values[key] = raw
	case slog.KindBool:
		row.values[key] = value.Bool()
	case slog.KindInt64:
		row.values[key] = value.Int64()
	case slog.KindUint64:
		row.values[key] = value.Uint64()
	case slog.KindFloat64:
		if n := value.Float64(); !math.IsNaN(n) && !math.IsInf(n, 0) {
			row.values[key] = n
		}
	case slog.KindDuration:
		row.values[key] = value.Duration().Milliseconds()
	case slog.KindTime:
		row.values[key] = value.Time().UTC().Format(time.RFC3339Nano)
	}
}

// SensitiveLogKey applies the same redaction to standalone attributes and
// attributes packed into a cause row.
func SensitiveLogKey(key string) bool {
	lower := strings.ToLower(key)
	for _, word := range []string{"token", "cookie", "password", "authorization", "secret", "prompt", "argv", "environment_values", "terminal_output", "auth_json"} {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}
