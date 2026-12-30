package observability

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Container IDs let a successful inventory retire deleted sandboxes. A cursor
// belongs to one runtime incarnation, even if the container survives a restart.
type auditCursor struct {
	Incarnation string
	Sequence    uint64
}

type cursorSnapshot struct {
	Installation string
	Cursors      map[string]auditCursor
}

type cursorFile struct {
	path        string
	dirty       bool
	byContainer map[string]auditCursor
}

// SetCursorFile enables restart checkpoints before the first collection.
// Lost checkpoints cause replay, never a jump to the end of the journal.
func (c *Collector) SetCursorFile(path string) {
	c.cursors = cursorFile{path: path, byContainer: make(map[string]auditCursor)}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil && len(data) > sha256.Size {
		body := data[sha256.Size:]
		sum := sha256.Sum256(body)
		var saved cursorSnapshot
		if bytes.Equal(data[:sha256.Size], sum[:]) && json.Unmarshal(body, &saved) == nil &&
			saved.Installation == c.recorder.installationID && saved.Cursors != nil {
			c.cursors.byContainer = saved.Cursors
			return
		}
	}
	c.logger.Warn("Cannot restore diagnostic cursors, replaying retained events")
}

func (f *cursorFile) update(container string, cursor auditCursor) {
	if cursor.Sequence == 0 {
		cursor = auditCursor{}
	}
	if f.path == "" || f.byContainer[container] == cursor {
		return
	}
	if cursor.Sequence == 0 {
		delete(f.byContainer, container)
	} else {
		f.byContainer[container] = cursor
	}
	f.dirty = true
}

// Replace the entire checkpoint once per changed pass. A crash before the
// rename is durable can at worst repeat a previously accepted page.
func (f *cursorFile) save(installation string) error {
	if !f.dirty {
		return nil
	}
	body, err := json.Marshal(cursorSnapshot{installation, f.byContainer})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".cursors-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(sum[:], body...))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err := os.Rename(tmp.Name(), f.path); err != nil {
		return err
	}
	f.dirty = false
	return nil
}
