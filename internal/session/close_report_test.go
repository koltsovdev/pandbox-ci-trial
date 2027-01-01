package session

import (
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

// boundedByMarshal is the earlier form of boundedCloseReport, which
// encodes the whole report again after each removed entry. The one-pass
// form must give the same report.
func boundedByMarshal(report CloseReport, limit int) (CloseReport, bool) {
	encoded, _ := json.Marshal(report)
	if len(encoded) <= limit {
		return report, false
	}
	for len(encoded) > limit {
		switch {
		case len(report.IgnoredFiles) > 0:
			report.IgnoredFiles = report.IgnoredFiles[:len(report.IgnoredFiles)-1]
		case len(report.UntrackedFiles) > 0:
			report.UntrackedFiles = report.UntrackedFiles[:len(report.UntrackedFiles)-1]
		case len(report.ModifiedFiles) > 0:
			report.ModifiedFiles = report.ModifiedFiles[:len(report.ModifiedFiles)-1]
		case len(report.LocalCommits) > 0:
			report.LocalCommits = report.LocalCommits[:len(report.LocalCommits)-1]
		case len(report.Stashes) > 0:
			report.Stashes = report.Stashes[:len(report.Stashes)-1]
		default:
			return report, true
		}
		encoded, _ = json.Marshal(report)
	}
	return report, true
}

// randomNames is a list as git status and find give it: nil, empty, or
// names of any length, with characters JSON escapes.
func randomNames(r *rand.Rand) []string {
	switch r.IntN(6) {
	case 0:
		return nil
	case 1:
		return []string{}
	}
	pieces := []string{"a", "src/", "é", "<", ">", "&", "\"", "\\", "\n", "\x01", "\u2028", "\xff", "界界", " "}
	names := make([]string, r.IntN(60))
	for i := range names {
		var name strings.Builder
		for n := r.IntN(12); n >= 0; n-- {
			name.WriteString(pieces[r.IntN(len(pieces))])
		}
		names[i] = name.String()
	}
	return names
}

// The one-pass bound keeps exactly the entries the earlier form kept, with
// the same flags, counts and truncation mark, for every limit from none to
// the whole report.
func TestBoundedCloseReportMatchesTheEarlierForm(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 1000 {
		report := CloseReport{Clean: r.IntN(2) == 0, ModifiedFiles: randomNames(r), UntrackedFiles: randomNames(r), IgnoredFiles: randomNames(r),
			LocalCommits: randomNames(r), Stashes: randomNames(r), AheadBy: r.IntN(5), HasUpstream: r.IntN(2) == 0,
			ActiveTerminal: r.IntN(2) == 0, ActiveExecutions: r.IntN(3), ActiveFileWrites: r.IntN(3)}
		full, _ := json.Marshal(report)
		limit := r.IntN(len(full) + 20)
		got, gotTruncated := boundedCloseReport(report, limit)
		want, wantTruncated := boundedByMarshal(report, limit)
		if !reflect.DeepEqual(got, want) || gotTruncated != wantTruncated {
			t.Fatalf("limit %d of %d:\n got %+v %v\nwant %+v %v", limit, len(full), got, gotTruncated, want, wantTruncated)
		}
		if encoded, _ := json.Marshal(got); gotTruncated && len(encoded) > limit && (len(got.IgnoredFiles)+len(got.UntrackedFiles)+
			len(got.ModifiedFiles)+len(got.LocalCommits)+len(got.Stashes)) > 0 {
			t.Fatalf("a truncated report of %d bytes keeps entries over the limit %d", len(encoded), limit)
		}
	}
}

// Many short names are bounded in one pass: each entry is encoded once,
// not the report once per removed entry.
func TestBoundedCloseReportOfManyShortNames(t *testing.T) {
	names := make([]string, 200_000)
	for i := range names {
		names[i] = "f"
	}
	report, truncated := BoundedCloseReport(CloseReport{UntrackedFiles: names, IgnoredFiles: names})
	encoded, _ := json.Marshal(report)
	if !truncated || len(encoded) > closeReportLimit || len(report.IgnoredFiles) != 0 || len(report.UntrackedFiles) == 0 {
		t.Fatalf("truncated=%v size=%d ignored=%d untracked=%d", truncated, len(encoded), len(report.IgnoredFiles), len(report.UntrackedFiles))
	}
}
