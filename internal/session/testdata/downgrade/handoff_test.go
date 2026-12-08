package session

// The lifecycle downgrade check: this release leaves a sandbox in the middle
// of its recovery, the deployed release before it runs its controller on
// that state over its own Mongo store, and this release reads the document
// that store saved. run.sh copies this file into this tree; the deployed
// tree's step (import_test.go) carries the same format. Go builds nothing
// under testdata.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// lifecycleHandoff is one sandbox document as the store holds it and its
// container as Docker reports it.
type lifecycleHandoff struct {
	Now      time.Time `bson:"now"`
	Document bson.Raw  `bson:"document"`
	// Committed: the release that ran last wrote the lifecycle; the store
	// then holds that release's whole lifecycle (CommitSessionLifecycle sets
	// it at once), else the document is unchanged.
	Committed bool `bson:"committed"`
	// Claims and Commits: the lifecycle writes the store applied for the
	// release that ran last (a claim changes the owner, a commit writes the
	// whole lifecycle).
	Claims    int `bson:"claims"`
	Commits   int `bson:"commits"`
	Container struct {
		Running        bool   `bson:"running"`
		StartedAt      string `bson:"started_at"`
		Incarnation    string `bson:"incarnation"`
		Starts         int    `bson:"starts"`
		ServiceRunning bool   `bson:"service_running"`
	} `bson:"container"`
}

// downgradeStates are the moments of a recovery an older release may find.
var downgradeStates = []string{
	"stopped-before-start",       // the container is stopped, recovery has not started it
	"started-answer-lost",        // the start happened, its confirmation was not saved
	"new-incarnation-unfinished", // the new runtime is saved, context and resources are not
}

func handoffDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("DOWNGRADE_DIR")
	if dir == "" {
		t.Skip("DOWNGRADE_DIR is not set: run testdata/downgrade/run.sh")
	}
	return dir
}

func writeHandoff(t *testing.T, name, stage string, state lifecycleHandoff) {
	t.Helper()
	data, err := bson.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(handoffDir(t), name+"."+stage+".bson"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readHandoff(t *testing.T, name, stage string) lifecycleHandoff {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(handoffDir(t), name+"."+stage+".bson"))
	if err != nil {
		t.Fatal(err)
	}
	var state lifecycleHandoff
	if err := bson.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

// documentRecord decodes a stored document as this release's store does.
func documentRecord(t *testing.T, document bson.Raw) Record {
	t.Helper()
	var record Record
	if err := bson.Unmarshal(document, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func mustDocument(t *testing.T, record Record) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
