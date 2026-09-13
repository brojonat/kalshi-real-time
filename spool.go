package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// The spool is a bounded staging area between this process and the analytics
// sink. The server appends rows, a goroutine flushes them to NDJSON, and the
// sink drains them into DuckLake.
//
// It is bounded because the sink *will* be down at some point, and the shared
// volume is an emptyDir on node disk: filling it does not just lose analytics,
// it can get the whole pod evicted and take the dashboard with it. A cap we
// enforce ourselves, well under the volume's own limit, means the failure mode
// is "we lost some observations and wrote down that we lost them" rather than
// "the node ran out of disk".
//
// NDJSON rather than Parquet: emitting Parquet from Go means a new dependency,
// while encoding/json is stdlib and DuckDB reads NDJSON natively. The files are
// local and deleted after ingest, so their size on disk is a staging concern,
// not a storage one.
type Spool struct {
	dir      string
	maxBytes int64
	logger   *slog.Logger

	mu     sync.Mutex
	tables map[string][]any

	// Counters. Dropped is the one that matters: nonzero means the archive has
	// a hole, and coverage should be able to say where.
	flushed    atomic.Int64
	rows       atomic.Int64
	dropped    atomic.Int64
	lastDropAt atomic.Int64 // unix seconds
}

func NewSpool(dir string, maxBytes int64, logger *slog.Logger) *Spool {
	return &Spool{
		dir:      dir,
		maxBytes: maxBytes,
		logger:   logger,
		tables:   make(map[string][]any),
	}
}

// Append buffers one row. It is called from the ingest path, so it does no IO
// and never blocks on anything slower than a mutex.
func (s *Spool) Append(table string, row any) {
	s.mu.Lock()
	s.tables[table] = append(s.tables[table], row)
	s.mu.Unlock()
}

// Run flushes on a fixed cadence until ctx is done, then flushes once more so
// a clean shutdown does not discard the last buffer.
func (s *Spool) Run(ctx interface{ Done() <-chan struct{} }, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.flush()
			return
		case <-ticker.C:
			s.flush()
		}
	}
}

// Usage reports how many bytes the spool is holding and its cap.
func (s *Spool) Usage() (used, max int64) {
	return s.dirBytes(), s.maxBytes
}

func (s *Spool) dirBytes() int64 {
	var total int64
	_ = filepath.Walk(s.dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// Stats for logging and health.
func (s *Spool) Stats() (flushed, rows, dropped int64) {
	return s.flushed.Load(), s.rows.Load(), s.dropped.Load()
}

// flush writes each buffered table to its own NDJSON batch.
//
// The size check happens before writing, not after: going over the cap and
// then trimming would mean the disk was already full at the moment it
// mattered.
func (s *Spool) flush() {
	s.mu.Lock()
	pending := s.tables
	s.tables = make(map[string][]any, len(pending))
	s.mu.Unlock()

	if len(pending) == 0 {
		return
	}

	used, max := s.Usage()
	if used >= max {
		// Drop, loudly. The rows are gone; coverage records that they were.
		var n int64
		for _, rows := range pending {
			n += int64(len(rows))
		}
		s.dropped.Add(n)
		s.lastDropAt.Store(time.Now().Unix())
		s.logger.Error("analytics spool full, dropping observations",
			"used_bytes", used, "max_bytes", max, "dropped_rows", n,
			"dropped_total", s.dropped.Load(),
			"hint", "the sink is not draining; observations for this window are lost")
		return
	}

	// Deterministic order so a partial failure is reproducible.
	names := make([]string, 0, len(pending))
	for name := range pending {
		names = append(names, name)
	}
	sort.Strings(names)

	batch := fmt.Sprintf("%d", time.Now().UnixNano())
	for _, table := range names {
		rows := pending[table]
		if len(rows) == 0 {
			continue
		}
		if err := s.writeBatch(table, batch, rows); err != nil {
			s.logger.Error("writing analytics batch", "table", table, "error", err)
			s.dropped.Add(int64(len(rows)))
			continue
		}
		s.flushed.Add(1)
		s.rows.Add(int64(len(rows)))
	}
}

func (s *Spool) writeBatch(table, batch string, rows []any) error {
	dir := filepath.Join(s.dir, "in", table)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating spool dir: %w", err)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			return fmt.Errorf("encoding row: %w", err)
		}
	}

	// Write then rename: the sink polls this directory and a partially written
	// file would be claimed and fail to parse.
	tmp := filepath.Join(dir, "."+batch+".tmp")
	final := filepath.Join(dir, batch+".ndjson")
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("writing batch: %w", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		return fmt.Errorf("publishing batch: %w", err)
	}
	return nil
}
