package kv

import (
	"context"
	"sync/atomic"
	"time"

	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"
)

// readStats counts the steps of one profiled query. Batches read in parallel add their own times, so the
// times of get, decode and filter are summed over workers; fetch is the wall time of the whole read.
type readStats struct {
	scanNs, scanKeys, scanIDs               atomic.Int64
	fetchNs, batches                        atomic.Int64
	getNs, getKeys, found, valueBytes       atomic.Int64
	decodeNs, filterNs, filterIn, filterOut atomic.Int64
}

type statsKey struct{}

func withStats(ctx context.Context, s *readStats) context.Context {
	return context.WithValue(ctx, statsKey{}, s)
}

// statsFrom returns the query's counters, nil when it is not profiled.
func statsFrom(ctx context.Context) *readStats {
	s, _ := ctx.Value(statsKey{}).(*readStats)
	return s
}

// since adds the time from t to c (t zero: not profiled).
func since(c *atomic.Int64, t time.Time) {
	if !t.IsZero() {
		c.Add(int64(time.Since(t)))
	}
}

// now is time.Now when s is not nil (profiled), else zero.
func now(s *readStats) time.Time {
	if s == nil {
		return time.Time{}
	}
	return time.Now()
}

// Profile runs q with its steps timed (stores.Profiler): the scan that finds the entities, then the read in
// batches split into getting the keys, decoding the values and running the filters.
func (d DB) Profile(ctx context.Context, reg *conn.Registry, q *stores.Query, in []stores.Key) (*result.StoreProfile, error) {
	s := &readStats{}
	var rows int64
	start := time.Now()
	err := streamKVS(withStats(ctx, s), reg, q, in, func([]any) error { rows++; return nil })
	if err != nil {
		return nil, err
	}
	p := &result.StoreProfile{Store: d.K.String(), Query: q.Render(), Rows: rows, Time: time.Since(start),
		DBHits: s.scanKeys.Load() + s.getKeys.Load(), PhaseTime: result.PhaseSelf}
	d2 := func(c *atomic.Int64) time.Duration { return time.Duration(c.Load()) }
	if s.scanKeys.Load() > 0 {
		p.Phases = append(p.Phases, result.Phase{Name: "scan", Time: d2(&s.scanNs), Rows: s.scanIDs.Load(), Hits: s.scanKeys.Load()})
	}
	p.Phases = append(p.Phases,
		result.Phase{Name: "fetch", Time: d2(&s.fetchNs), Rows: rows, Hits: s.batches.Load()},
		result.Phase{Name: "get", Depth: 1, Time: d2(&s.getNs), Rows: s.found.Load(), Hits: s.getKeys.Load(), Bytes: s.valueBytes.Load()},
		result.Phase{Name: "decode", Depth: 1, Time: d2(&s.decodeNs), Rows: s.found.Load()},
		result.Phase{Name: "filter", Depth: 1, Time: d2(&s.filterNs), Rows: s.filterOut.Load(), Hits: s.filterIn.Load()})
	p.Raw = map[string]any{"scan_keys": s.scanKeys.Load(), "scan_ids": s.scanIDs.Load(), "batches": s.batches.Load(),
		"get_keys": s.getKeys.Load(), "found": s.found.Load(), "value_bytes": s.valueBytes.Load(),
		"filter_in": s.filterIn.Load(), "filter_out": s.filterOut.Load()}
	return p, nil
}
