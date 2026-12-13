package kv

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"polystore_database/src/go/base/codec"
	"polystore_database/src/go/base/id"
	"polystore_database/src/go/query/ir"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"
	"polystore_database/src/go/stores/internal/lower"
)

// mapKV is an in-memory conn.KV (Scan is not needed here).
type mapKV struct {
	m    map[string][]byte
	gets atomic.Int64
}

func (s *mapKV) Get(key []byte) ([]byte, bool, error) {
	s.gets.Add(1)
	v, ok := s.m[string(key)]
	return v, ok, nil
}
func (s *mapKV) Write(*conn.KVBatch) error                             { return nil }
func (s *mapKV) Scan(_, _ []byte, _ func(key, val []byte) error) error { return nil }

// multiKV adds MultiGet and counts its calls.
type multiKV struct {
	*mapKV
	multi, sorted atomic.Int64
}

func (s *multiKV) MultiGet(keys [][]byte, sorted bool) ([][]byte, []bool, error) {
	s.multi.Add(1)
	if sorted {
		if !slices.IsSortedFunc(keys, bytes.Compare) {
			return nil, nil, fmt.Errorf("keys passed as sorted are not")
		}
		s.sorted.Add(1)
	}
	vals, found := make([][]byte, len(keys)), make([]bool, len(keys))
	for i, k := range keys {
		vals[i], found[i] = s.m[string(k)]
	}
	return vals, found, nil
}

func TestFetchBatchesAgree(t *testing.T) {
	const n = 1000
	base := &mapKV{m: map[string][]byte{}}
	ids := make([]id.UUID, n)
	for i := range ids {
		var raw [16]byte
		raw[14], raw[15] = byte(i>>8), byte(i)
		ids[i] = id.Make(raw)
		enc, err := codec.EncodeForKVS(int64(i), "long")
		if err != nil {
			t.Fatal(err)
		}
		base.m[string(codec.BuildEntityKey("Person", ids[i], "age"))] = enc
		if i%3 != 0 { // some entities lack the name
			base.m[string(codec.BuildEntityKey("Person", ids[i], "name"))] = []byte("p")
		}
	}
	// reverse half of the ids so that some batches are not sorted
	for i, j := 0, n/2-1; i < j; i, j = i+1, j-1 {
		ids[i], ids[j] = ids[j], ids[i]
	}
	k := &stores.KVSQuery{
		Label: "Person", Alias: "p", Props: []string{"name", "age"},
		Types:   map[string]string{"name": "string", "age": "long"},
		Filters: []ir.Expr{&ir.Bin{Op: ">=", L: &ir.Column{Key: "p.age"}, R: &ir.Lit{Val: int64(10)}}},
	}
	q := &stores.Query{Columns: []string{"p", "p.name", "p.age"}}
	run := func(kv conn.KV, f stores.KVFetch) [][]any {
		var out [][]any
		err := fetchKVS(context.Background(), kv, q, k, ids, f, func(v []any) error {
			out = append(out, v)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := run(base, stores.KVFetch{})
	if len(want) != n-10 {
		t.Fatalf("key by key: %d rows, want %d", len(want), n-10)
	}
	for _, f := range []stores.KVFetch{{BatchKeys: 1}, {BatchKeys: 64}, {BatchKeys: 64, Parallelism: 4}, {BatchKeys: 5000, Parallelism: 3}, {Parallelism: 8}} {
		m := &multiKV{mapKV: &mapKV{m: base.m}}
		if got := run(m, f); !reflect.DeepEqual(got, want) {
			t.Errorf("%+v: rows differ from key by key", f)
		}
		if f.BatchKeys > 0 {
			if wantCalls := int64((n + f.BatchKeys - 1) / f.BatchKeys); m.multi.Load() != wantCalls || m.gets.Load() != 0 {
				t.Errorf("%+v: %d MultiGet / %d Get, want %d / 0", f, m.multi.Load(), m.gets.Load(), wantCalls)
			}
			if f.BatchKeys == 64 && m.sorted.Load() == 0 { // the ids of the second half ascend
				t.Errorf("%+v: no batch passed as sorted", f)
			}
		} else if m.multi.Load() != 0 {
			t.Errorf("%+v: MultiGet used with BatchKeys 0", f)
		}
	}
}

// sortedKV is an in-memory conn.KV with an ordered Scan.
type sortedKV struct{ mapKV }

func (s *sortedKV) Scan(start, limit []byte, fn func(key, val []byte) error) error {
	keys := make([]string, 0, len(s.m))
	for k := range s.m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if bytes.Compare([]byte(k), start) < 0 || (limit != nil && bytes.Compare([]byte(k), limit) >= 0) {
			continue
		}
		if err := fn([]byte(k), s.m[k]); err != nil {
			return err
		}
	}
	return nil
}

// TestIndexScanAgrees checks that a scan narrowed by the reverse index (equality or range) returns the same rows
// as a scan of every entity key, and that the index is used only where its bounds are exact.
func TestIndexScanAgrees(t *testing.T) {
	kv := &sortedKV{mapKV{m: map[string][]byte{}}}
	names := []string{"", "a", "ab", "abc", "b", "ba", "é"}
	put := func(u id.UUID, prop, typ string, v any) {
		enc, err := codec.EncodeForKVS(v, typ)
		if err != nil {
			t.Fatal(err)
		}
		kv.m[string(codec.BuildEntityKey("Person", u, prop))] = enc
		kv.m[string(codec.BuildIndexKey("Person", prop, enc, u))] = nil
	}
	for i := range 200 {
		var raw [16]byte
		raw[0], raw[15] = byte(i*37), byte(i)
		u := id.Make(raw)
		put(u, "age", "int", int32(i-50))
		if i%4 != 0 { // some entities lack the name
			put(u, "name", "string", names[i%len(names)])
		}
	}
	own := map[string]lower.Owner{"p": {Kind: ir.NodeObj, Labels: []string{"Person"}}}
	types := func(_ ir.ObjKind, _ []string, prop string) string {
		return map[string]string{"age": "int", "name": "string"}[prop]
	}
	col := func(p string) ir.Expr { return &ir.Column{Key: "p." + p} }
	lit := func(v any) ir.Expr { return &ir.Lit{Val: v} }
	cmp := func(op string, l, r ir.Expr) ir.Expr { return &ir.Bin{Op: op, L: l, R: r} }
	and := func(l, r ir.Expr) ir.Expr { return &ir.Bin{Op: "AND", L: l, R: r} }
	cases := []struct {
		name  string
		pred  ir.Expr
		index string // "eq", "range" or "" (full scan)
	}{
		{"ge", cmp(">=", col("age"), lit(int64(10))), "range"},
		{"gt", cmp(">", col("age"), lit(int64(10))), "range"},
		{"le negative", cmp("<=", col("age"), lit(int64(-3))), "range"},
		{"lt", cmp("<", col("age"), lit(int64(0))), "range"},
		{"flipped", cmp("<", lit(int64(10)), col("age")), "range"},
		{"between", and(cmp(">=", col("age"), lit(int64(-5))), cmp("<", col("age"), lit(int64(7)))), "range"},
		{"empty range", and(cmp(">", col("age"), lit(int64(7))), cmp("<", col("age"), lit(int64(3)))), "range"},
		{"integral float", cmp("<=", col("age"), lit(float64(20))), "range"},
		{"fractional float", cmp("<", col("age"), lit(20.5)), ""},
		{"eq int", cmp("=", col("age"), lit(int64(42))), "eq"},
		{"eq wins", and(cmp(">", col("age"), lit(int64(0))), cmp("=", col("name"), lit("ab"))), "eq"},
		{"string ge", cmp(">=", col("name"), lit("ab")), "range"},
		{"string gt", cmp(">", col("name"), lit("ab")), "range"},
		{"string lt", cmp("<", col("name"), lit("b")), "range"},
		{"string le", cmp("<=", col("name"), lit("ab")), "range"},
		{"not comparable", cmp("<>", col("age"), lit(int64(3))), ""},
	}
	ids := func(k *stores.KVSQuery, mode stores.KVIndex) []string {
		q := &stores.Query{Columns: []string{"p"}}
		u, err := scanKVS(context.Background(), kv, k, mode)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		if err := fetchKVS(context.Background(), kv, q, k, u, stores.KVFetch{}, func(v []any) error {
			out = append(out, v[0].(string))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(out)
		return out
	}
	for _, c := range cases {
		newQuery := func() *stores.KVSQuery {
			return &stores.KVSQuery{Label: "Person", Alias: "p", Scan: true, Props: []string{"age", "name"},
				Types: map[string]string{"age": "int", "name": "string"}, Filters: []ir.Expr{c.pred}}
		}
		full := newQuery()
		k := newQuery()
		indexConds(k, c.pred, own, types)
		got := map[bool]string{true: "eq"}[k.PrimaryEq != nil]
		if k.PrimaryRange != nil {
			got = "range"
		}
		if got != c.index {
			t.Errorf("%s: index %q, want %q", c.name, got, c.index)
		}
		want := ids(full, stores.KVIndexSeek)
		for _, mode := range []stores.KVIndex{stores.KVIndexSeek, stores.KVIndexScan, stores.KVIndexOff} {
			if have := ids(k, mode); !reflect.DeepEqual(have, want) {
				t.Errorf("%s, %s: %d rows with the index, %d with a full scan", c.name, mode, len(have), len(want))
			}
		}
		if c.name == "ge" && len(want) != 140 {
			t.Errorf("ge: %d rows, want 140", len(want))
		}
	}
}

// TestReadStats checks the counters of a profiled read: keys asked and found, value bytes and the filter.
func TestReadStats(t *testing.T) {
	const n = 300
	m := &multiKV{mapKV: &mapKV{m: map[string][]byte{}}}
	ids := make([]id.UUID, n)
	for i := range ids {
		var raw [16]byte
		raw[14], raw[15] = byte(i>>8), byte(i)
		ids[i] = id.Make(raw)
		enc, err := codec.EncodeForKVS(int64(i), "long")
		if err != nil {
			t.Fatal(err)
		}
		m.m[string(codec.BuildEntityKey("Person", ids[i], "age"))] = enc
		if i%3 != 0 {
			m.m[string(codec.BuildEntityKey("Person", ids[i], "name"))] = []byte("p")
		}
	}
	k := &stores.KVSQuery{
		Label: "Person", Alias: "p", Props: []string{"name", "age"},
		Types:   map[string]string{"name": "string", "age": "long"},
		Filters: []ir.Expr{&ir.Bin{Op: ">=", L: &ir.Column{Key: "p.age"}, R: &ir.Lit{Val: int64(10)}}},
	}
	q := &stores.Query{Columns: []string{"p", "p.name", "p.age"}}
	s := &readStats{}
	var rows int64
	err := fetchKVS(withStats(context.Background(), s), m, q, k, ids, stores.KVFetch{BatchKeys: 64, Parallelism: 4},
		func([]any) error { rows++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if rows != n-10 || s.batches.Load() != 5 || s.getKeys.Load() != 2*n || s.found.Load() != n+n*2/3 ||
		s.filterIn.Load() != n || s.filterOut.Load() != n-10 || s.valueBytes.Load() == 0 || s.fetchNs.Load() == 0 {
		t.Errorf("rows %d, stats batches %d keys %d found %d in %d out %d bytes %d fetch %d", rows, s.batches.Load(),
			s.getKeys.Load(), s.found.Load(), s.filterIn.Load(), s.filterOut.Load(), s.valueBytes.Load(), s.fetchNs.Load())
	}
}
