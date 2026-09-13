package main

import (
	"fmt"
	"html/template"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The lake page answers one question: is the archive actually accumulating?
//
// A row count alone cannot answer it -- a stalled sink and a quiet market both
// show a number that is not going up. So freshness leads, and every tile that
// can go stale says how stale it is. This is the same lesson the dashboard
// learned when a health indicator that could not report ill health hid a dead
// deployment for 27 days.

type lakeTile struct {
	Label     string
	ValueText string
	Unit      string
	Note      string
	Level     string // ok | warning | critical
	Spark     template.HTML
}

type lakeMeter struct {
	Label string
	Text  string
	Pct   int
	Level string
}

type lakeRow struct {
	Name       string
	Rows       string
	Newest     string
	Age        string
	Stale      bool
	Files      string
	Bytes      string
	Partitions string

	// Inlined marks a table whose rows are still in the catalog rather than in
	// Parquet, so that "0 files, 0 B" beside a real row count reads as a stage
	// rather than as a fault.
	Inlined bool
}

type lakeData struct {
	Have        bool
	ReportedAt  string
	ReportAge   string
	Reporting   bool
	Catalog     string
	DataPath    string
	Snapshots   string
	LastCompact string
	QueryMs     int
	Tiles       []lakeTile
	Meters      []lakeMeter
	Rows        []lakeRow
	Gaps        []lakeGapRow
	SpoolNote   string
	InlinedNote bool
}

type lakeGapRow struct {
	From string
	For  string
}

// staleAfter is how long a table may go without a new row before the page says
// so. Generous: settlements only move when markets settle, and coverage beats
// once a minute.
const staleAfter = 15 * time.Minute

// reportStaleAfter is how long the whole report may be stale before the page
// stops trusting any of it. If the sink is not reporting, the numbers below are
// a photograph of the past and should not be read as current.
const reportStaleAfter = 5 * time.Minute

func (r *Renderer) lakeView() lakeData {
	data := lakeData{}

	stats, ok := r.lake.Latest()
	if !ok {
		return data
	}
	data.Have = true

	age := time.Since(stats.ReportedAt)
	data.ReportedAt = stats.ReportedAt.Local().Format("15:04:05")
	data.ReportAge = humanDuration(age)
	data.Reporting = age < reportStaleAfter
	data.Catalog = stats.Catalog
	data.DataPath = stats.DataPath
	data.Snapshots = humanCount(float64(stats.Snapshots))
	data.QueryMs = stats.QueryMs
	data.LastCompact = "never"
	if !stats.LastCompact.IsZero() {
		data.LastCompact = humanDuration(time.Since(stats.LastCompact)) + " ago"
	}

	tables := append([]LakeTable(nil), stats.Tables...)
	sort.Slice(tables, func(i, j int) bool { return tables[i].Rows > tables[j].Rows })

	var totalRows, totalBytes, totalFiles int64
	for _, t := range tables {
		totalRows += t.Rows
		totalBytes += t.Bytes
		totalFiles += t.Files

		row := lakeRow{
			Name:       t.Name,
			Rows:       humanCount(float64(t.Rows)),
			Files:      humanCount(float64(t.Files)),
			Bytes:      humanBytes(t.Bytes),
			Partitions: humanCount(float64(t.Partitions)),
			Newest:     "—",
			Age:        "—",
			Inlined:    t.Files == 0 && t.Inlined > 0,
		}
		if row.Inlined {
			row.Files, row.Bytes = "—", "inlined"
			data.InlinedNote = true
		}
		if !t.Newest.IsZero() {
			since := time.Since(t.Newest)
			row.Newest = t.Newest.Local().Format("15:04:05")
			row.Age = humanDuration(since)
			// quotes and coverage should always be moving; the others move only
			// when the exchange gives them something.
			row.Stale = since > staleAfter && (t.Name == "quotes" || t.Name == "coverage")
		}
		data.Rows = append(data.Rows, row)
	}

	// Freshness first: it is the number that distinguishes a working archive
	// from a stopped one, which a row count cannot.
	quotes := findTable(tables, "quotes")
	freshness := lakeTile{Label: "Quote freshness", Unit: "", Level: "ok"}
	if quotes != nil && !quotes.Newest.IsZero() {
		since := time.Since(quotes.Newest)
		freshness.ValueText = humanDuration(since)
		freshness.Note = "since the newest observation"
		switch {
		case since > staleAfter:
			freshness.Level = "critical"
		case since > staleAfter/3:
			freshness.Level = "warning"
		}
	} else {
		freshness.ValueText = "—"
		freshness.Note = "no observations yet"
		freshness.Level = "warning"
	}
	data.Tiles = append(data.Tiles, freshness)

	if quotes != nil {
		data.Tiles = append(data.Tiles, lakeTile{
			Label:     "Observations",
			ValueText: humanCount(float64(quotes.Rows)),
			Note:      "quote changes recorded",
			Level:     "ok",
			Spark:     sparkline(r.lake.rowSeries("quotes")),
		})
	}

	data.Tiles = append(data.Tiles,
		lakeTile{Label: "Rows", ValueText: humanCount(float64(totalRows)), Note: "across all tables", Level: "ok"},
		lakeTile{Label: "On disk", ValueText: humanBytes(totalBytes), Note: fmt.Sprintf("%s parquet files", humanCount(float64(totalFiles))), Level: "ok"},
		lakeTile{Label: "Snapshots", ValueText: data.Snapshots, Note: "last compaction " + data.LastCompact, Level: "ok"},
	)

	r.addSpoolMeters(&data)

	for _, g := range stats.CoverageGaps {
		data.Gaps = append(data.Gaps, lakeGapRow{
			From: g.From.Local().Format("Mon 15:04:05"),
			For:  humanDuration(time.Duration(g.Seconds) * time.Second),
		})
	}
	return data
}

func findTable(tables []LakeTable, name string) *LakeTable {
	for i := range tables {
		if tables[i].Name == name {
			return &tables[i]
		}
	}
	return nil
}

// addSpoolMeters folds in the half of the picture only this process can see.
// The sink cannot report on a spool it is failing to drain.
func (r *Renderer) addSpoolMeters(data *lakeData) {
	if r.spool == nil {
		data.SpoolNote = "recording is disabled (ANALYTICS_WORKDIR unset)"
		return
	}

	used, max := r.spool.Usage()
	_, rows, dropped := r.spool.Stats()

	data.Meters = append(data.Meters, gaugeMeter("Spool", float64(used), float64(max),
		humanBytes(used)+" of "+humanBytes(max)))

	note := fmt.Sprintf("%s rows spooled", humanCount(float64(rows)))
	if dropped > 0 {
		note += fmt.Sprintf(" · %s DROPPED — the sink is not draining",
			humanCount(float64(dropped)))
	}
	data.SpoolNote = note
}

func gaugeMeter(label string, used, limit float64, text string) lakeMeter {
	m := lakeMeter{Label: label, Text: text, Level: "ok"}
	if limit <= 0 {
		return m
	}
	m.Pct = int(100 * used / limit)
	if m.Pct > 100 {
		m.Pct = 100
	}
	switch {
	case m.Pct >= 90:
		m.Level = "critical"
	case m.Pct >= 75:
		m.Level = "warning"
	}
	return m
}

// sparkline is a trend, not a chart: no axes, no labels, just the shape.
func sparkline(series []float64) template.HTML {
	const w, h, pad = 160.0, 36.0, 3.0
	if len(series) < 2 {
		return template.HTML(`<svg class="spark" viewBox="0 0 160 36" width="160" height="36" role="img" aria-label="not enough samples yet"></svg>`)
	}

	lo, hi := series[0], series[0]
	for _, v := range series {
		lo, hi = minf(lo, v), maxf(hi, v)
	}
	if hi == lo {
		hi = lo + 1 // a flat series is a flat line, not a divide by zero
	}

	pts := make([]string, 0, len(series))
	for i, v := range series {
		x := pad + (w-2*pad)*float64(i)/float64(len(series)-1)
		y := h - pad - (h-2*pad)*(v-lo)/(hi-lo)
		pts = append(pts, fmt.Sprintf("%.1f,%.1f", x, y))
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="spark" viewBox="0 0 %g %g" width="%g" height="%g" role="img" aria-label="trend">`, w, h, w, h)
	fmt.Fprintf(&b, `<polyline points="%s" fill="none" stroke="#22c55e" stroke-width="1.5"/>`, strings.Join(pts, " "))
	last := strings.Split(pts[len(pts)-1], ",")
	fmt.Fprintf(&b, `<circle cx="%s" cy="%s" r="2.5" fill="#22c55e"/>`, last[0], last[1])
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

func minf(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func humanBytes(v int64) string {
	f := float64(v)
	switch {
	case f >= 1<<30:
		return strconv.FormatFloat(f/(1<<30), 'f', 1, 64) + " GB"
	case f >= 1<<20:
		return strconv.FormatFloat(f/(1<<20), 'f', 1, 64) + " MB"
	case f >= 1<<10:
		return strconv.FormatFloat(f/(1<<10), 'f', 0, 64) + " KB"
	}
	return strconv.FormatInt(v, 10) + " B"
}
