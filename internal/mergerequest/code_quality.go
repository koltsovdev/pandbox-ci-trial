package mergerequest

import (
	"cmp"
	"encoding/json"
	"strings"
)

// CodeQuality is the Code Quality report of a job. Unreadable: the job has a
// report, and nothing is known about what it says.
type CodeQuality struct {
	Unreadable bool
	Findings   []Finding // the most severe first
	More       int       // findings beyond these
}

type Finding struct {
	Severity    string // blocker, critical, major, minor or info
	Description string
	Path        string
	Line        int
	URL         string // the file at the commit of the pipeline
}

// UnmarshalJSON reads an entry of the report. Its place is given by lines or
// by positions.
func (f *Finding) UnmarshalJSON(raw []byte) error {
	var entry struct {
		Description string `json:"description"`
		Severity    string `json:"severity"`
		Location    struct {
			Path  string `json:"path"`
			Lines struct {
				Begin int `json:"begin"`
			} `json:"lines"`
			Positions struct {
				Begin struct {
					Line int `json:"line"`
				} `json:"begin"`
			} `json:"positions"`
		} `json:"location"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return err
	}
	*f = Finding{Severity: strings.ToLower(entry.Severity), Description: entry.Description, Path: strings.TrimPrefix(entry.Location.Path, "./"),
		Line: cmp.Or(entry.Location.Lines.Begin, entry.Location.Positions.Begin.Line)}
	return nil
}
