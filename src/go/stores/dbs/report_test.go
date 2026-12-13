package dbs

import (
	"context"
	"testing"
	"time"

	"polystore_database/src/go/base/kind"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"
)

// countingDB is a database whose cache counter counts the rows it has streamed.
type countingDB struct {
	stores.DB
	streamed int64
}

func (f *countingDB) Stream(_ context.Context, _ *conn.Registry, _ *stores.Query, _ []stores.Key, emit func([]any) error) error {
	for i := range 3 {
		f.streamed++
		if err := emit([]any{int64(i)}); err != nil {
			return err
		}
	}
	return nil
}

func (f *countingDB) CacheCounters(context.Context, *conn.Registry) (map[string]int64, error) {
	return map[string]int64{"block_cache_hit": f.streamed, "read_bytes": 10 * f.streamed}, nil
}

func (*countingDB) CacheSummary(d map[string]int64) (hits, misses, readBytes int64) {
	return d["block_cache_hit"], 0, d["read_bytes"]
}

// TestCountedReport checks that a profile of a CacheCounter database carries the counter difference of its
// own run only, that the rows still reach emit, and that emit may call the same database again (rows are
// passed after the hold ends).
func TestCountedReport(t *testing.T) {
	f := &countingDB{}
	saved := all[kind.LevelDB]
	all[kind.LevelDB] = f
	defer func() { all[kind.LevelDB] = saved }()

	s := NewSession(nil)
	q := &stores.Query{Store: kind.LevelDB, Columns: []string{"c0"}, Body: &stores.TextBody{Text: "scan"}}
	done := make(chan struct{})
	var rep stores.Report
	var err error
	go func() {
		defer close(done)
		nested := false
		rep, err = s.StreamReport(context.Background(), q, nil, func([]any) error {
			if !nested {
				nested = true
				_, err := s.StreamReport(context.Background(), q, nil, func([]any) error { return nil }, true)
				return err
			}
			return nil
		}, true)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a nested profiled call on the same database blocked")
	}
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rows != 3 {
		t.Errorf("rows = %d, want 3", rep.Rows)
	}
	p := rep.Profile
	if p == nil {
		t.Fatal("no profile")
	}
	if p.Rows != 3 || p.CacheHits != 3 || p.ReadBytes != 30 || p.Cache["block_cache_hit"] != 3 {
		t.Errorf("profile = rows %d hits %d bytes %d cache %v, want the report run only (3, 3, 30)",
			p.Rows, p.CacheHits, p.ReadBytes, p.Cache)
	}
}
