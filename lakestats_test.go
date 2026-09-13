package main

import (
	"encoding/json"
	"testing"
	"time"
)

// The sink writes this file and the server decodes it; nothing type-checks the
// boundary between them. A Python isoformat() on a naive datetime has no UTC
// offset, Go's time.Time requires RFC3339, and one bad timestamp fails the
// whole document -- so the dashboard went blank rather than showing one stale
// column. The sink now stamps UTC explicitly; this holds it to that.
func TestSinkReportDecodes(t *testing.T) {
	const report = `{
	  "reported_at": "2026-09-13T20:52:42.466899+00:00",
	  "catalog": "postgres://***:***@host/db",
	  "snapshots": 325,
	  "query_ms": 812,
	  "tables": [
	    {"name":"quotes","rows":76620,"files":957,"bytes":3569127,
	     "partitions":1,"inlined":0,"newest":"2026-09-13T20:52:10.988922+00:00"},
	    {"name":"coverage","rows":78,"files":0,"bytes":0,
	     "partitions":0,"inlined":78,"newest":null}
	  ],
	  "coverage_gaps": [
	    {"from":"2026-09-13T18:00:00+00:00","to":"2026-09-13T18:20:00+00:00","seconds":1200}
	  ]
	}`

	var s LakeStats
	if err := json.Unmarshal([]byte(report), &s); err != nil {
		t.Fatalf("decoding the sink's report: %v", err)
	}
	if len(s.Tables) != 2 {
		t.Fatalf("tables = %d, want 2", len(s.Tables))
	}
	if got := s.Tables[0].Newest; !got.Equal(time.Date(2026, 9, 13, 20, 52, 10, 988922000, time.UTC)) {
		t.Errorf("newest = %v", got)
	}
	// A null newest must decode to the zero time, which the view renders as an
	// em dash rather than as 1 January year 1.
	if !s.Tables[1].Newest.IsZero() {
		t.Errorf("null newest = %v, want zero", s.Tables[1].Newest)
	}
	if len(s.CoverageGaps) != 1 {
		t.Fatalf("gaps = %d, want 1", len(s.CoverageGaps))
	}
}
