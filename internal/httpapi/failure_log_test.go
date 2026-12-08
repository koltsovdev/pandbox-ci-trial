package httpapi

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// failureLogLimit bounds one retained component log; the remainder is dropped.
const failureLogLimit = 16 << 20

// failureLog collects a component's structured log in a private file and keeps
// a copy only when the test fails. CI retains
// "$PANDBOX_CI_PROGRESS_LOG.<name>.log" through the existing artifact pattern;
// without that variable the copy goes to the system temporary directory,
// because the private file is removed with t.TempDir.
// A service that outlives the test may keep logging; those records are dropped.
type failureLog struct {
	mu       sync.Mutex
	file     *os.File
	written  int
	finished bool
}

func newFailureLog(t *testing.T, name string) *slog.Logger {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), name+"-*.log")
	if err != nil {
		t.Fatal(err)
	}
	sink := &failureLog{file: file}
	t.Cleanup(func() { sink.finish(t, name) })
	return slog.New(slog.NewTextHandler(sink, nil))
}

func (l *failureLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.finished || l.written+len(p) > failureLogLimit {
		return len(p), nil
	}
	l.written += len(p)
	return l.file.Write(p)
}

func (l *failureLog) finish(t *testing.T, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.finished = true
	defer l.file.Close()
	progress := os.Getenv("PANDBOX_CI_PROGRESS_LOG")
	if !t.Failed() {
		return
	}
	destination := progress + "." + name + ".log"
	if progress == "" {
		kept, err := os.CreateTemp("", "pandbox-"+name+"-*.log")
		if err != nil {
			t.Logf("%s log was not retained: %v", name, err)
			return
		}
		destination = kept.Name()
		kept.Close()
	}
	if err := copyFailureLog(l.file, destination); err != nil {
		t.Logf("%s log was not retained: %v", name, err)
		return
	}
	if progress == "" {
		t.Logf("%s log retained at %s", name, destination)
		return
	}
	t.Logf("%s log retained as CI artifact %s", name, filepath.Base(destination))
}

func copyFailureLog(source *os.File, destination string) error {
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return err
	}
	target, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	return errors.Join(err, target.Close())
}

// A failing test without the CI artifact destination names a log path that
// still exists after the test, with the component's records in it.
func TestFailureLogIsRetainedAfterALocalFailure(t *testing.T) {
	if os.Getenv("PANDBOX_FAILURE_LOG_CHILD") == "1" {
		newFailureLog(t, "component").Info("diagnostic record")
		t.Fail()
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^TestFailureLogIsRetainedAfterALocalFailure$", "-test.v", "-test.count=1")
	child.Env = append(os.Environ(), "PANDBOX_FAILURE_LOG_CHILD=1", "PANDBOX_CI_PROGRESS_LOG=", "TMPDIR="+t.TempDir())
	output, err := child.CombinedOutput()
	if err == nil {
		t.Fatalf("the child test must fail:\n%s", output)
	}
	named := regexp.MustCompile(`component log retained at (\S+)`).FindSubmatch(output)
	if named == nil {
		t.Fatalf("no retained log was named:\n%s", output)
	}
	retained, err := os.ReadFile(string(named[1]))
	if err != nil || !strings.Contains(string(retained), "diagnostic record") {
		t.Fatalf("the named log %s is not usable after the test: %v %q", named[1], err, retained)
	}
}
