// Package feedopen carries optional feed, page and HTTP timing measurements.
package feedopen

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"time"
)

// MaxSamples bounds the samples taken from one browser batch, as the browser
// bounds the samples it sends.
const MaxSamples = 8

// MaxElapsedMS bounds a sample: the browser ends every attempt after 60 s.
const MaxElapsedMS = 120_000

// Outcomes are the ways one opening ends. Only shown reached the last post.
var Outcomes = []string{"shown", "empty", "error", "hidden", "interrupted", "timeout"}

// Sample is one checked opening. Stage times are milliseconds after the
// click, or -1 when the opening ended before the stage.
type Sample struct {
	Entry            string
	Outcome          string
	ElapsedMS        int64
	ConversationMS   int64
	HistoryRequestMS int64
	HistoryMS        int64
}

// Batch is what one browser batch reported: the openings it finished since
// the last report, the samples it could not keep, and the samples it sent.
type Batch struct {
	Completed      int64
	Dropped        int64
	Samples        []Sample
	Browser        []BrowserSample
	BrowserDropped int64
}

// Sink receives batches from the HTTP handler. Record must not block.
type Sink interface {
	Record(Batch)
	RecordHTTP(group string, status int, first, total time.Duration, size int64)
}

type wireSample struct {
	Entry            string `json:"entry"`
	Outcome          string `json:"outcome"`
	ElapsedMS        *int64 `json:"elapsed_ms"`
	ConversationMS   *int64 `json:"conversation_ms"`
	HistoryRequestMS *int64 `json:"history_request_ms"`
	HistoryMS        *int64 `json:"history_ms"`
}

// Decode checks the browser's samples one by one. A malformed, unknown or
// impossible sample is skipped without affecting the other samples; a missing,
// negative or fractional duration never becomes zero.
func Decode(raw []json.RawMessage) []Sample {
	samples := []Sample{}
	for _, item := range raw[:min(len(raw), MaxSamples)] {
		var wire wireSample
		if strictDecode(item, &wire) != nil || !slices.Contains([]string{"sidebar", "direct", "reload", "home", "questions"}, wire.Entry) || !slices.Contains(Outcomes, wire.Outcome) ||
			wire.ElapsedMS == nil || *wire.ElapsedMS < 0 || *wire.ElapsedMS > MaxElapsedMS {
			continue
		}
		sample := Sample{Entry: wire.Entry, Outcome: wire.Outcome, ElapsedMS: *wire.ElapsedMS, ConversationMS: -1, HistoryRequestMS: -1, HistoryMS: -1}
		// Stages happen in this order and never after the end.
		previous, valid := int64(0), true
		for _, stage := range []struct {
			value  *int64
			target *int64
		}{{wire.ConversationMS, &sample.ConversationMS}, {wire.HistoryRequestMS, &sample.HistoryRequestMS}, {wire.HistoryMS, &sample.HistoryMS}} {
			if stage.value == nil {
				continue
			}
			if *stage.value < previous || *stage.value > sample.ElapsedMS {
				valid = false
				break
			}
			previous, *stage.target = *stage.value, *stage.value
		}
		if valid {
			samples = append(samples, sample)
		}
	}
	return samples
}

// Count reads one browser counter, or 0 when it is not a safe non-negative
// integer.
func Count(raw json.RawMessage) int64 {
	var value int64
	if len(raw) == 0 || strictDecode(raw, &value) != nil || value < 0 || value > 1<<53-1 {
		return 0
	}
	return value
}

func strictDecode(raw json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return io.ErrUnexpectedEOF
	}
	return nil
}
