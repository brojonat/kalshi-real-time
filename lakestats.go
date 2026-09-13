package main

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"
)

// Lake statistics come from the sink, not from here.
//
// This process holds no lake credentials on purpose -- it has the Kalshi key
// and nothing else -- so it cannot query DuckLake to find out how the archive
// is doing. The sink can, and writes what it sees to a file in the volume the
// two already share. No endpoint, no token, no HTTP client in the sink: the
// containers are in one pod with a shared disk, which is the whole mechanism.
//
// The numbers that only *this* side knows -- how full the spool is, how many
// observations were dropped -- are added at render time. Between them the page
// answers the question that matters: is the archive actually accumulating, and
// if not, which half is broken.

// LakeTable is one table's state as the sink sees it.
type LakeTable struct {
	Name       string    `json:"name"`
	Rows       int64     `json:"rows"`
	Newest     time.Time `json:"newest"`
	Files      int64     `json:"files"`
	Bytes      int64     `json:"bytes"`
	Partitions int64     `json:"partitions"`

	// Rows DuckLake is still holding in the catalog rather than in Parquet.
	// Small writes are inlined until enough accumulate, so a low-rate table can
	// hold real data while owning no files at all.
	Inlined int64 `json:"inlined"`
}

// LakeStats is the whole report.
type LakeStats struct {
	ReportedAt   time.Time   `json:"reported_at"`
	Catalog      string      `json:"catalog"` // redacted by the sink
	DataPath     string      `json:"data_path"`
	Snapshots    int64       `json:"snapshots"`
	LastCompact  time.Time   `json:"last_compact"`
	QueryMs      int         `json:"query_ms"`
	Tables       []LakeTable `json:"tables"`
	CoverageGaps []Gap       `json:"coverage_gaps"`
}

// Gap is a stretch where nothing was watching, derived from the heartbeat
// table. It is the reason coverage exists: without it a quiet market and a
// dead collector look identical.
type Gap struct {
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Seconds float64   `json:"seconds"`
}

// lakeHistoryPoints is how many reports to keep for sparklines. At the sink's
// reporting cadence this is a couple of hours, which is long enough to see a
// stall start and short enough to stay in memory.
const lakeHistoryPoints = 60

// LakeState caches the latest report plus enough history to draw a trend.
type LakeState struct {
	mu      sync.RWMutex
	latest  *LakeStats
	history []*LakeStats
}

func NewLakeState() *LakeState { return &LakeState{} }

func (s *LakeState) Put(stats *LakeStats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest = stats
	s.history = append(s.history, stats)
	if len(s.history) > lakeHistoryPoints {
		s.history = s.history[len(s.history)-lakeHistoryPoints:]
	}
}

func (s *LakeState) Latest() (*LakeStats, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.latest, s.latest != nil
}

// rowSeries returns the row count for one table across history, for a
// sparkline. Gaps in reporting show up as a shorter series rather than a
// fabricated flat line.
func (s *LakeState) rowSeries(table string) []float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]float64, 0, len(s.history))
	for _, h := range s.history {
		for _, t := range h.Tables {
			if t.Name == table {
				out = append(out, float64(t.Rows))
				break
			}
		}
	}
	return out
}

// WatchFile re-reads the sink's report whenever it changes.
//
// Polling a file rather than receiving a push: the report is a handful of
// numbers written by a sibling container into a directory this process already
// owns, and a stat call every few seconds is cheaper than the endpoint, token
// and HTTP client the push would have cost on both sides.
func (s *LakeState) WatchFile(ctx context.Context, path string, every time.Duration, onChange func()) {
	t := time.NewTicker(every)
	defer t.Stop()

	var lastMod time.Time
	check := func() {
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().After(lastMod) {
			return
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return
		}
		var stats LakeStats
		if err := json.Unmarshal(raw, &stats); err != nil {
			return // a half-written file; the next tick gets the whole one
		}
		lastMod = info.ModTime()
		if stats.ReportedAt.IsZero() {
			stats.ReportedAt = info.ModTime()
		}
		s.Put(&stats)
		onChange()
	}

	check()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			check()
		}
	}
}
