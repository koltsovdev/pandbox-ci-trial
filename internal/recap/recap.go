// Package recap defines the bounded session description and its durable schedule.
package recap

import (
	"strings"
	"time"
	"unicode"
)

const MaxCharacters = 200
const IdleDelay = 30 * time.Minute

type Record struct {
	SourceExecutionID string    `bson:"source_execution_id,omitempty" json:"-"`
	Summary           string    `bson:"summary" json:"summary"`
	UpdatedAt         time.Time `bson:"updated_at" json:"updated_at"`
	ThreadID          string    `bson:"thread_id" json:"-"`
	CadenceBucket     int       `bson:"cadence_bucket" json:"-"`
	IdleEvent         string    `bson:"idle_event" json:"-"`
	Cadence           *Cadence  `bson:"cadence,omitempty" json:"-"`
}

type Cadence struct {
	LastCompleted string `bson:"last_completed"`
	Count         int    `bson:"count"`
}

type Source struct {
	ThreadID  string        `json:"thread_id"`
	Completed int           `json:"completed"`
	LastEvent time.Time     `json:"last_event"`
	Revision  string        `json:"revision"`
	Busy      bool          `json:"busy"`
	History   string        `json:"history"`
	Native    *NativeWindow `json:"native,omitempty"`
}

type NativeMessage struct {
	Role   string `json:"role"`
	Text   string `json:"text"`
	Time   string `json:"time"`
	Marker string `json:"marker"`
}

type NativeWindow struct {
	First     NativeMessage   `json:"first"`
	Recent    []NativeMessage `json:"recent"`
	Completed []string        `json:"completed"`
	State     string          `json:"state"`
	StartSeen bool            `json:"start_seen"`
	EndSeen   bool            `json:"end_seen"`
	LastInput string          `json:"last_input"`
	Boundary  string          `json:"boundary"`
	LastEvent string          `json:"last_event"`
}

// CountCompleted advances from the last published marker using the proof in
// the current bounded window. A gap contributes only the turns still visible.
func CountCompleted(previous *Record, source Source) *Cadence {
	if source.Native == nil {
		return nil
	}
	var count Cadence
	if previous != nil && previous.ThreadID == source.ThreadID && previous.Cadence != nil {
		count = *previous.Cadence
	}
	if source.Native.State == "unknown" {
		return &count
	}
	complete := source.Native.Completed
	for i, marker := range complete {
		if marker == count.LastCompleted {
			complete = complete[i+1:]
			break
		}
	}
	if len(complete) != 0 {
		count.LastCompleted = complete[len(complete)-1]
		count.Count += len(complete)
	}
	return &count
}

// Due counts successful turns only: 1, 4, 7... Idle refreshes leave this cadence
// intact and happen once per meaningful activity revision, not every 30 minutes.
func Due(previous *Record, source Source, now time.Time) (cadence, idle bool) {
	count := source.Completed
	sameThread := previous != nil && previous.ThreadID == source.ThreadID
	previousBucket := -1
	if sameThread {
		previousBucket = previous.CadenceBucket
	}
	if current := CountCompleted(previous, source); current != nil {
		count = current.Count
		if !sameThread || previous.Cadence == nil {
			previousBucket = -1
		}
	}
	if source.ThreadID == "" || count < 1 || source.History == "" || source.Native != nil && source.Native.State == "unknown" {
		return
	}
	cadence = !source.Busy && cadenceBucket(count) > previousBucket
	idle = !source.LastEvent.IsZero() && !now.Before(source.LastEvent.Add(IdleDelay)) && (!sameThread || previous.IdleEvent != source.Revision)
	return
}

func cadenceBucket(count int) int {
	if count < 1 {
		return -1
	}
	return (count - 1) / 3
}

func Normalize(text string) string {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	chars := []rune(text)
	if len(chars) > MaxCharacters {
		text = string(chars[:MaxCharacters-1]) + "…"
	}
	return text
}
