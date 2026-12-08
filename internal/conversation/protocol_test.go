package conversation

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Regression tests over live-protocol transcripts.
// testdata/protocol holds stdout rows recorded by tools/live-protocol-probe
// from the installed CLIs (claude 2.1.318 stream-json, codex 0.166.0
// app-server) against loopback provider fixtures. They pin the protocol facts
// the conversation engine relies on; a new CLI version is re-recorded with
// the probe and must keep these facts or change the engine with them.

type protocolRow struct {
	raw    []byte
	fields map[string]any
}

func loadProtocol(t *testing.T, name string) []protocolRow {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", "protocol", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var rows []protocolRow
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 1<<20), 1<<20)
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		var fields map[string]any
		if err := json.Unmarshal(line, &fields); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rows = append(rows, protocolRow{raw: line, fields: fields})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func (r protocolRow) out() bool { return r.fields["dir"] == "out" }

func (r protocolRow) str(key string) string {
	value, _ := r.fields[key].(string)
	return value
}

// observeAll runs a parser over the stdout rows of one process and returns
// the observations in order.
func observeAll(rows []protocolRow, parse func([]byte) []observation, process float64) []observation {
	var out []observation
	for _, row := range rows {
		if row.fields["process"] == process && row.out() {
			out = append(out, parse(row.raw)...)
		}
	}
	return out
}
