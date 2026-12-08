package sessionrecap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

func (w *Worker) executionThread(ctx context.Context, s session.Record, r execution.Record) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var pending, thread string
	total := 0
	err := w.Executions.Stream(execution.WithStreamPurpose(ctx, "recap_binding"), s.OwnerID, r.ID, 0, func(f execution.StreamFrame) error {
		if f.Gap != nil {
			return errStopBinding
		}
		if f.Output == nil || f.Output.Stream != "stdout" {
			return nil
		}
		data := []byte(f.Output.Data)
		if f.Output.Encoding == "base64" {
			var e error
			data, e = base64.StdEncoding.DecodeString(f.Output.Data)
			if e != nil {
				return errStopBinding
			}
		}
		total += len(data)
		if total > 256<<10 {
			return errStopBinding
		}
		pending += string(data)
		for {
			end := strings.IndexByte(pending, '\n')
			if end < 0 {
				break
			}
			line := pending[:end]
			pending = pending[end+1:]
			var event struct {
				Type     string `json:"type"`
				ThreadID string `json:"thread_id"`
			}
			if json.Unmarshal([]byte(line), &event) == nil && event.Type == "thread.started" && validThread.MatchString(event.ThreadID) {
				thread = event.ThreadID
				return errStopBinding
			}
		}
		return nil
	})
	if errors.Is(err, errStopBinding) {
		err = nil
	}
	return thread, err
}
