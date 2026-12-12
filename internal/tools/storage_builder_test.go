package tools

import (
	"testing"
)

func TestBuildxTotalsReadsOnlyTheSummary(t *testing.T) {
	total, reclaimable := buildxTotals([]byte("ID\tRECLAIMABLE\tSIZE\nxyz\ttrue\t9GB\nShared:\t0B\nPrivate:\t863.9MB\nReclaimable:\t863.9MB\nTotal:\t\t863.9MB\n"))
	if total == nil || *total != 863_900_000 || reclaimable == nil || *reclaimable != 863_900_000 {
		t.Fatalf("%v %v", total, reclaimable)
	}
	if total, _ := buildxTotals([]byte("error: no builder\n")); total != nil {
		t.Fatal("totals from an error")
	}
}
