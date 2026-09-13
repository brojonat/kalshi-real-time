package main

import (
	"regexp"
	"strings"
	"testing"
)

var idRE = regexp.MustCompile(`<rect[^>]*\bid="([^"]+)"`)

func rectIDs(html string) []string {
	var out []string
	for _, m := range idRE.FindAllStringSubmatch(html, -1) {
		out = append(out, m[1])
	}
	return out
}

// Datastar morphs each frame into the live DOM. Elements without a stable id
// are matched by position, so when the book changes shape every rect after the
// change inherits a different price -- and the CSS transition on .lvl animates
// that reassignment as though the bar had moved. That is what made the depth
// chart look like it collapsed to zero and grew back, worst at the extremes
// where the largest levels sit and the reassignment travels furthest.
//
// The invariant: a price that survives a reshape keeps its id.
func TestBookBarsKeepTheirIdentityAcrossAReshape(t *testing.T) {
	before := string(bookChart(
		[]Level{{60, 900}, {61, 400}, {62, 120}},
		[]Level{{64, 80}, {65, 5000}},
	))
	// The 61c bid fills and a new ask appears: every rect after 61 would shift
	// a slot under positional matching.
	after := string(bookChart(
		[]Level{{60, 900}, {62, 120}},
		[]Level{{63, 40}, {64, 80}, {65, 5000}},
	))

	for _, want := range []string{"lvl-bid-60", "lvl-bid-62", "lvl-ask-64", "lvl-ask-65"} {
		if !strings.Contains(before, `id="`+want+`"`) {
			t.Errorf("before: missing %s", want)
		}
		if !strings.Contains(after, `id="`+want+`"`) {
			t.Errorf("after: missing %s -- it would be matched positionally", want)
		}
	}
	// The filled level is gone rather than handed to a neighbour.
	if strings.Contains(after, `id="lvl-bid-61"`) {
		t.Error("after: 61c bid filled but its bar survived")
	}
	// A bid and an ask at the same price must not collide.
	both := string(bookChart([]Level{{50, 10}}, []Level{{50, 20}}))
	if ids := rectIDs(both); len(ids) != 2 || ids[0] == ids[1] {
		t.Errorf("bid and ask at 50c share an id: %v", ids)
	}
}

// Ids must be unique within a frame, or the morph has to guess.
func TestChartElementIDsAreUnique(t *testing.T) {
	html := string(bookChart(
		[]Level{{10, 1}, {20, 2}, {30, 3}},
		[]Level{{40, 4}, {50, 5}, {60, 6}},
	))
	seen := map[string]bool{}
	for _, id := range rectIDs(html) {
		if seen[id] {
			t.Errorf("duplicate id %q", id)
		}
		seen[id] = true
	}
	if len(seen) != 6 {
		t.Errorf("got %d ids, want 6", len(seen))
	}
}

// Tickers carry dots, which must not leak into an id unescaped.
func TestElemIDSanitisesTickers(t *testing.T) {
	got := elemID("pt", "KXBTCD-26SEP1319-T76599.99")
	if want := "pt-KXBTCD-26SEP1319-T76599_99"; got != want {
		t.Errorf("elemID() = %q, want %q", got, want)
	}
	// Distinct tickers must stay distinct.
	if elemID("pt", "A.B") == elemID("pt", "A-B") {
		t.Error("sanitising collapsed two distinct tickers onto one id")
	}
}
