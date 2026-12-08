package recap

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestBoundedCadenceAndMarkerOutsideWindow(t *testing.T) {
	now := time.Now()
	window := &NativeWindow{State: "idle"}
	source := Source{ThreadID: "thread", Native: window, History: "User: check cadence", LastEvent: now}
	var previous *Record
	for n := 1; n <= 10; n++ {
		window.Completed = append(window.Completed, strconv.Itoa(n))
		if len(window.Completed) > 5 {
			window.Completed = window.Completed[1:]
		}
		cadence, idle := Due(previous, source, now)
		want := n == 1 || n == 4 || n == 7 || n == 10
		current := CountCompleted(previous, source)
		if current.Count != n || current.LastCompleted != strconv.Itoa(n) || cadence != want || idle {
			t.Fatalf("turn %d: %v %v %+v", n, cadence, idle, current)
		}
		if cadence {
			previous = &Record{ThreadID: source.ThreadID, Cadence: current, CadenceBucket: cadenceBucket(n)}
		}
	}
	window.Completed = []string{"18", "19"}
	if current := CountCompleted(previous, source); current.Count != 12 || current.LastCompleted != "19" {
		t.Fatalf("gap must contribute only the two proven turns: %+v", current)
	}
	window.State = "unknown"
	if current := CountCompleted(previous, source); *current != *previous.Cadence {
		t.Fatalf("unknown state advanced the proven marker: %+v", current)
	}
	if cadence, idle := Due(previous, source, now.Add(IdleDelay)); cadence || idle {
		t.Fatal("an unconfirmed window scheduled an update")
	}
}

func TestCadenceBSONUpgradeAndRollback(t *testing.T) {
	type legacy struct {
		ThreadID      string `bson:"thread_id"`
		CadenceBucket int    `bson:"cadence_bucket"`
		IdleEvent     string `bson:"idle_event"`
	}
	old := legacy{ThreadID: "thread", CadenceBucket: 17, IdleEvent: "old-revision"}
	data, err := bson.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var upgraded Record
	if err := bson.Unmarshal(data, &upgraded); err != nil || upgraded.Cadence != nil {
		t.Fatalf("old record cannot load: %+v, %v", upgraded, err)
	}
	now := time.Now()
	source := Source{ThreadID: old.ThreadID, History: "User: fix login", LastEvent: now.Add(-IdleDelay), Revision: "v2:new",
		Native: &NativeWindow{State: "idle", Completed: []string{"reachable-turn"}}}
	cadence, idle := Due(&upgraded, source, now)
	updatedCadence := CountCompleted(&upgraded, source)
	if !cadence || !idle || updatedCadence.Count != 1 || updatedCadence.LastCompleted != "reachable-turn" {
		t.Fatalf("upgrade did not start from observed history: %v %v %+v", cadence, idle, updatedCadence)
	}
	upgraded.Cadence = updatedCadence
	upgraded.CadenceBucket = cadenceBucket(updatedCadence.Count)
	upgraded.IdleEvent = source.Revision
	if cadence, idle := Due(&upgraded, source, now.Add(IdleDelay)); cadence || idle {
		t.Fatal("rebaseline repeated with the same normalized revision")
	}
	data, err = bson.Marshal(upgraded)
	if err != nil {
		t.Fatal(err)
	}
	var rollback legacy
	if err := bson.Unmarshal(data, &rollback); err != nil ||
		rollback != (legacy{ThreadID: old.ThreadID, CadenceBucket: 0, IdleEvent: source.Revision}) {
		t.Fatalf("old projection cannot load the optional cadence: %+v, %v", rollback, err)
	}
	oldSource := Source{ThreadID: old.ThreadID, History: source.History, LastEvent: source.LastEvent, Revision: old.IdleEvent, Completed: 52}
	legacyPrevious := Record{ThreadID: rollback.ThreadID, CadenceBucket: rollback.CadenceBucket, IdleEvent: rollback.IdleEvent}
	if cadence, idle := Due(&legacyPrevious, oldSource, now); !cadence || !idle {
		t.Fatal("rollback should reconcile the legacy count and idle fingerprint once")
	}
	legacyPrevious.IdleEvent = oldSource.Revision
	legacyPrevious.CadenceBucket = cadenceBucket(oldSource.Completed)
	if cadence, idle := Due(&legacyPrevious, oldSource, now.Add(IdleDelay)); cadence || idle {
		t.Fatal("rollback rebaseline repeated")
	}
}

func TestCadenceAndIdleRefresh(t *testing.T) {
	now := time.Now()
	s := Source{ThreadID: "thread", History: "User: fix login", LastEvent: now, Revision: "r1"}
	var previous *Record
	for n := 0; n <= 10; n++ {
		s.Completed = n
		cadence, idle := Due(previous, s, now)
		want := n == 1 || n == 4 || n == 7 || n == 10
		if cadence != want || idle {
			t.Fatalf("turn %d: %v %v", n, cadence, idle)
		}
		if cadence {
			previous = &Record{ThreadID: s.ThreadID, CadenceBucket: (n - 1) / 3}
		}
	}
	s.Completed = 11
	if cadence, idle := Due(previous, s, now.Add(IdleDelay-time.Second)); cadence || idle {
		t.Fatal("early idle")
	}
	if cadence, idle := Due(previous, s, now.Add(IdleDelay)); cadence || !idle {
		t.Fatal("missing idle refresh")
	}
	previous.IdleEvent = s.Revision
	if cadence, idle := Due(previous, s, now.Add(2*IdleDelay)); cadence || idle {
		t.Fatal("idle repeatedly billed")
	}
	s.Revision = "r2"
	s.LastEvent = now.Add(IdleDelay)
	if _, idle := Due(previous, s, now.Add(2*IdleDelay)); !idle {
		t.Fatal("new activity needs idle refresh")
	}
	s.Completed = 13
	if cadence, _ := Due(previous, s, now); !cadence {
		t.Fatal("idle changed 1/4/7 cadence")
	}
	s.Busy = true
	if cadence, idle := Due(previous, s, s.LastEvent.Add(IdleDelay-time.Second)); cadence || idle {
		t.Fatal("active turn generated recap before inactivity deadline")
	}
	if cadence, idle := Due(previous, s, s.LastEvent.Add(IdleDelay)); cadence || !idle {
		t.Fatal("unfinished turn suppressed inactivity recap")
	}
	previous.IdleEvent = s.Revision
	if cadence, idle := Due(previous, s, s.LastEvent.Add(2*IdleDelay)); cadence || idle {
		t.Fatal("unfinished idle turn repeatedly billed")
	}
	s.Busy = false
	s.ThreadID = "replacement"
	s.Completed = 1
	if cadence, _ := Due(previous, s, now); !cadence {
		t.Fatal("replacement inherited old schedule")
	}
}
func TestBoundedUnicodeAndPrivateState(t *testing.T) {
	text := Normalize("\n" + strings.Repeat("Я🤖", 150) + "\x00")
	if utf8.RuneCountInString(text) != 200 || !utf8.ValidString(text) {
		t.Fatal("bad unicode limit")
	}
	encoded, _ := json.Marshal(Record{Summary: text, ThreadID: "private-thread", SourceExecutionID: "private-exec", IdleEvent: "private-event", CadenceBucket: 77})
	if strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "bucket") {
		t.Fatal("internal checkpoint leaked")
	}
}
