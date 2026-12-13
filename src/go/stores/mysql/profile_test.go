package mysql

import (
	"testing"
	"time"
)

func TestAnalyzeRoot(t *testing.T) {
	for out, want := range map[string]struct {
		d    time.Duration
		rows int64
	}{
		"-> Filter: (Person.id = 1)  (cost=1136 rows=1064) (actual time=1.24..1.81 rows=1 loops=1)\n    -> Table scan (actual time=0.02..1.45 rows=10295 loops=1)": {1810 * time.Microsecond, 1},
		"-> Rows fetched before execution  (cost=0..0 rows=1) (actual time=250e-6..250e-6 rows=1 loops=1)":                                                         {250 * time.Nanosecond, 1},
		"-> Zero rows (no matching row)  (cost=0..0 rows=0)":                                                                                                       {0, 0},
	} {
		d, rows := analyzeRoot(out)
		if d != want.d || rows != want.rows {
			t.Errorf("%q: got %v %d, want %v %d", out, d, rows, want.d, want.rows)
		}
	}
}

func TestAnalyzePhases(t *testing.T) {
	out := "-> Filter: (Person.id = 1)  (cost=1136 rows=1064) (actual time=1.24..1.81 rows=1 loops=1)\n" +
		"    -> Index lookup on Person using PRIMARY (uuid=x)  (cost=0.25 rows=1) (actual time=0.002..0.003 rows=2 loops=10)\n" +
		"        -> Table scan on t  (cost=1 rows=1) (never executed)"
	got := analyzePhases(out)
	want := []struct {
		name  string
		depth int
		d     time.Duration
		rows  int64
	}{
		{"Filter: (Person.id = 1)", 0, 1810 * time.Microsecond, 1},
		{"Index lookup on Person using PRIMARY (uuid=x)", 1, 30 * time.Microsecond, 20},
		{"Table scan on t", 2, 0, 0},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d phases: %+v", len(got), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Name != w.name || g.Depth != w.depth || g.Time != w.d || g.Rows != w.rows {
			t.Errorf("phase %d: got %+v, want %+v", i, g, w)
		}
	}
}
