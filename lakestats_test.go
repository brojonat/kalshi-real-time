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

// Everything the UI shows is an instant, and it shows them all the same way.
// These used to disagree: "updated" rendered in UTC, "closes" through Local(),
// both truncated to a wall clock. A bare 22:10:46 cannot say whether it is
// seconds or days old, which is what made a quiet market look like a dead feed.
func TestTimestampsAreFullISO8601(t *testing.T) {
	instant := time.Date(2026, 9, 13, 22, 10, 46, 0, time.UTC)
	if got, want := stamp(instant), "2026-09-13T22:10:46Z"; got != want {
		t.Errorf("stamp() = %q, want %q", got, want)
	}

	// A non-UTC input must still render as the same instant in UTC, rather
	// than leaking whatever zone the server happens to run in.
	zone := time.FixedZone("PDT", -7*3600)
	if got, want := stamp(instant.In(zone)), "2026-09-13T22:10:46Z"; got != want {
		t.Errorf("stamp() on a shifted zone = %q, want %q", got, want)
	}

	// Close times arrive as RFC3339 strings from Kalshi and must round-trip.
	if got, want := closeTime("2026-09-16T21:00:00Z"), "2026-09-16T21:00:00Z"; got != want {
		t.Errorf("closeTime() = %q, want %q", got, want)
	}
	if got := closeTime("not a time"); got != "--" {
		t.Errorf("closeTime(bad) = %q, want %q", got, "--")
	}
}

// The legend used a flat 150px stride per entry, which collided as soon as
// close times became full ISO 8601 instants -- three expirations overlapped
// into "closes 2026-09-13T23:0...es 2026-09-14T21:0...". The invariant is that
// two entries sharing a line never overlap, whatever the labels say.
func TestLegendEntriesNeverOverlap(t *testing.T) {
	for _, n := range []int{1, 2, 3, 4, 6} {
		labels := make([]string, n)
		for i := range labels {
			labels[i] = "closes 2026-09-13T23:00:00Z"
		}
		xs, ys, lines := layOutLegend(labels)
		if lines < 1 {
			t.Fatalf("n=%d: lines = %d", n, lines)
		}
		for i := range labels {
			end := xs[i] + legendMarker + float64(len(labels[i]))*legendCharW
			if end > chartW-padR+0.01 {
				t.Errorf("n=%d: entry %d runs to %.1f, past the plot edge %.1f",
					n, i, end, chartW-padR)
			}
			for j := i + 1; j < len(labels); j++ {
				if ys[i] == ys[j] && xs[j] < end {
					t.Errorf("n=%d: entries %d and %d overlap on the same line (%.1f < %.1f)",
						n, i, j, xs[j], end)
				}
			}
		}
	}
}
