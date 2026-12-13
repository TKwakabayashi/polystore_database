// Package kv compiles store queries to key-value fetch plans and runs them on LevelDB or RocksDB.
package kv

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"polystore_database/src/go/query/eval"
	"polystore_database/src/go/stores/internal/lower"
	"slices"
	"strings"
	"time"

	"polystore_database/src/go/base/codec"
	"polystore_database/src/go/base/id"
	"polystore_database/src/go/base/kind"
	"polystore_database/src/go/query/ir"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"

	"golang.org/x/sync/errgroup"
)

func lowerKVS(q *ir.StoreQuery, types stores.TypeFn) (*stores.Query, error) {
	ops := lower.Chain(q.Ops)
	if ops == nil {
		return nil, lower.Unsupported("kvs query with a join")
	}
	own := lower.Owners(q.Ops)
	k := &stores.KVSQuery{Types: map[string]string{}}
	for _, op := range ops {
		switch x := op.(type) {
		case *ir.Boundary:
			if len(x.Cols) != 1 {
				return nil, lower.Unsupported("kvs query keyed by %v", x.Cols)
			}
			o := own[x.Cols[0]]
			if len(o.Labels) != 1 {
				return nil, lower.Unsupported("kvs label of %s", x.Cols[0])
			}
			k.Label, k.Alias = o.Labels[0], x.Cols[0]
		case *ir.EntityScan:
			if len(x.Labels) != 1 {
				return nil, lower.Unsupported("kvs scan needs one label")
			}
			k.Label, k.Alias, k.Scan = x.Labels[0], x.Alias, true
		case *ir.GetProperty:
			if k.Label == "" {
				if len(x.Labels) != 1 {
					return nil, lower.Unsupported("kvs label of %s", x.Alias)
				}
				k.Label, k.Alias = x.Labels[0], x.Alias
			}
			if x.Alias != k.Alias {
				return nil, lower.Unsupported("property of %s in a kvs query on %s", x.Alias, k.Alias)
			}
			k.Props = lower.AppendNew(k.Props, x.Prop)
			k.Types[x.Prop] = types(x.Kind, x.Labels, x.Prop)
		case *ir.Filter:
			k.Filters = append(k.Filters, x.Pred)
			if k.Scan {
				indexConds(k, x.Pred, own, types)
			}
		default:
			return nil, lower.Unsupported("%T in a kvs query", op)
		}
	}
	kinds := make([]stores.ColKind, len(q.Outputs))
	for i, col := range q.Outputs {
		if col == k.Alias {
			kinds[i] = stores.KindIdent
			continue
		}
		if !lower.Contains(k.Props, lower.PropOf(col)) {
			return nil, lower.Unsupported("kvs output %s not fetched", col)
		}
	}
	return &stores.Query{Store: q.Store, Columns: q.Outputs, ColKinds: kinds, InKeys: q.Keys, Body: k}, nil
}

// indexConds picks the conditions of pred the reverse index can answer: an equality if there is one, otherwise
// the bounds of a range on one property (the first property with a range). The conditions stay in k.Filters, so
// the index only narrows the scan.
func indexConds(k *stores.KVSQuery, pred ir.Expr, own map[string]lower.Owner, types stores.TypeFn) {
	if b, ok := pred.(*ir.Bin); ok && b.Op == "AND" {
		indexConds(k, b.L, own, types)
		indexConds(k, b.R, own, types)
		return
	}
	if k.PrimaryEq != nil {
		return
	}
	prop, op, val, typ, ok := indexCmp(k.Alias, pred, own, types)
	if !ok {
		return
	}
	if op == "=" {
		k.PrimaryEq, k.PrimaryRange = &stores.KVSEq{Prop: prop, Value: val}, nil
		k.Types[prop] = typ
		return
	}
	if !rangeable(typ) {
		return
	}
	r := k.PrimaryRange
	if r == nil {
		r = &stores.KVSRange{Prop: prop}
	} else if r.Prop != prop {
		return
	}
	switch op {
	case ">", ">=":
		if r.Lo == nil {
			r.Lo, r.LoIncl = val, op == ">="
		}
	case "<", "<=":
		if r.Hi == nil {
			r.Hi, r.HiIncl = val, op == "<="
		}
	}
	k.PrimaryRange = r
	k.Types[prop] = typ
}

// indexCmp reads `alias.p op literal` (or `literal op alias.p`, flipped) with op one of = < <= > >=. The literal
// is converted to the property's type; it is refused when the reverse index cannot encode it, or when the
// conversion would move a bound (a fractional number against an integer property).
func indexCmp(alias string, e ir.Expr, own map[string]lower.Owner, types stores.TypeFn) (prop, op string, val any, typ string, ok bool) {
	bin, isBin := e.(*ir.Bin)
	if !isBin {
		return
	}
	op = bin.Op
	c, isCol := bin.L.(*ir.Column)
	lit, isLit := bin.R.(*ir.Lit)
	if !isCol || !isLit {
		if c, isCol = bin.R.(*ir.Column); !isCol {
			return
		}
		if lit, isLit = bin.L.(*ir.Lit); !isLit {
			return
		}
		op = map[string]string{"=": "=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}[op]
	}
	switch op {
	case "=", "<", "<=", ">", ">=":
	default:
		return
	}
	if lit.Val == nil || !strings.HasPrefix(c.Key, alias+".") {
		return
	}
	typ = lower.ColType(c.Key, own, types)
	if typ == "" || codec.HasNoValueIndex(typ) {
		return
	}
	switch strings.ToLower(typ) {
	case "int", "integer", "long":
		switch f := lit.Val.(type) {
		case float64:
			if f != math.Trunc(f) {
				return
			}
		case float32:
			if float64(f) != math.Trunc(float64(f)) {
				return
			}
		}
	}
	val = lower.Typed(lit.Val, typ)
	if _, err := indexValue(val, typ); err != nil {
		return
	}
	return lower.PropOf(c.Key), op, val, typ, true
}

// rangeable reports whether the byte order of the encoded values of type typ is their value order.
func rangeable(typ string) bool {
	switch strings.ToLower(typ) {
	case "int", "integer", "long", "date", "datetime", "string", "text":
		return true
	}
	return false
}

func streamKVS(ctx context.Context, reg *conn.Registry, q *stores.Query, in []stores.Key, emit func([]any) error) error {
	kv, ok := reg.KV(q.Store)
	if !ok {
		return fmt.Errorf("executor: kvs not connected")
	}
	k := q.KVPlan()
	var ids []id.UUID
	if k.Scan {
		st := statsFrom(ctx)
		t := now(st)
		var err error
		if ids, err = scanKVS(ctx, kv, k, stores.KVFetchFrom(ctx).Index); err != nil {
			return err
		}
		if st != nil {
			since(&st.scanNs, t)
			st.scanIDs.Add(int64(len(ids)))
		}
	} else {
		for _, key := range in {
			ids = append(ids, key[0])
		}
	}
	return fetchKVS(ctx, kv, q, k, ids, stores.KVFetchFrom(ctx), emit)
}

// fetchKVS reads the properties of ids in batches of f.BatchKeys (one MultiGet each when the store has one),
// f.Parallelism batches at a time, and emits the rows that pass the filters in the order of ids.
func fetchKVS(ctx context.Context, kv conn.KV, q *stores.Query, k *stores.KVSQuery, ids []id.UUID, f stores.KVFetch, emit func([]any) error) error {
	size, multi := f.BatchKeys, f.BatchKeys > 0
	if size < 1 {
		size = 1024 // key by key; batches only bound cancellation checks and parallel work
	}
	var batches [][]id.UUID
	for i := 0; i < len(ids); i += size {
		batches = append(batches, ids[i:min(i+size, len(ids))])
	}
	par := max(f.Parallelism, 1)
	if st := statsFrom(ctx); st != nil {
		st.batches.Add(int64(len(batches)))
		defer since(&st.fetchNs, time.Now())
	}
	for w := 0; w < len(batches); w += par {
		win := batches[w:min(w+par, len(batches))]
		rows := make([][][]any, len(win))
		if len(win) == 1 {
			r, err := fetchBatch(ctx, kv, q, k, win[0], multi)
			if err != nil {
				return err
			}
			rows[0] = r
		} else {
			g, gctx := errgroup.WithContext(ctx)
			for i, b := range win {
				g.Go(func() error {
					r, err := fetchBatch(gctx, kv, q, k, b, multi)
					rows[i] = r
					return err
				})
			}
			if err := g.Wait(); err != nil {
				return err
			}
		}
		for _, rs := range rows {
			for _, vals := range rs {
				if err := emit(vals); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// fetchBatch reads the properties of ids (with one GetMany when multi, otherwise key by key) and returns the
// output rows that pass the filters.
func fetchBatch(ctx context.Context, kv conn.KV, q *stores.Query, k *stores.KVSQuery, ids []id.UUID, multi bool) ([][]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Keys go in ascending property order, so that ascending ids make the whole batch sorted (RocksDB then skips its sort).
	np := len(k.Props)
	order := make([]int, np)
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return strings.Compare(k.Props[a], k.Props[b]) })
	slot := make([]int, np) // slot[pi]: position of property pi among an entity's keys
	for pos, pi := range order {
		slot[pi] = pos
	}
	keys := make([][]byte, 0, len(ids)*np)
	for _, u := range ids {
		for _, pi := range order {
			keys = append(keys, codec.BuildEntityKey(k.Label, u, k.Props[pi]))
		}
	}
	var raws [][]byte
	var found []bool
	st := statsFrom(ctx)
	t := now(st)
	if multi {
		sorted := slices.IsSortedFunc(keys, bytes.Compare)
		var err error
		if raws, found, err = conn.GetMany(kv, keys, sorted); err != nil {
			return nil, err
		}
	} else {
		raws, found = make([][]byte, len(keys)), make([]bool, len(keys))
		for i, key := range keys {
			v, ok, err := kv.Get(key)
			if err != nil {
				return nil, err
			}
			raws[i], found[i] = v, ok
		}
	}
	if st != nil {
		since(&st.getNs, t)
		st.getKeys.Add(int64(len(keys)))
		var n, b int64
		for i, ok := range found {
			if ok {
				n++
				b += int64(len(raws[i]))
			}
		}
		st.found.Add(n)
		st.valueBytes.Add(b)
	}
	var out [][]any
	for j, u := range ids {
		r := eval.Row{k.Alias: u}
		t := now(st)
		for pi, p := range k.Props {
			raw, ok := raws[j*np+slot[pi]], found[j*np+slot[pi]]
			if !ok {
				r[k.Alias+"."+p] = nil
				continue
			}
			// A present key with an empty value is the empty string (DecodeValue turns empty into nil, so it is handled first).
			// Values are decoded to their declared type before the filters run (so datetimes are not compared as strings).
			var v any
			if len(raw) == 0 && isStringType(k.Types[p]) {
				v = ""
			} else {
				v = codec.DecodeValue(raw, k.Types[p])
			}
			r[k.Alias+"."+p] = eval.Decode(v, stores.KindValue, k.Types[p])
		}
		if st != nil {
			since(&st.decodeNs, t)
			t = time.Now()
		}
		keep := true
		for _, f := range k.Filters {
			v, err := eval.Eval(f, r)
			if err != nil {
				return nil, err
			}
			if !eval.Truthy(v) {
				keep = false
				break
			}
		}
		if st != nil && len(k.Filters) > 0 {
			since(&st.filterNs, t)
			st.filterIn.Add(1)
			if keep {
				st.filterOut.Add(1)
			}
		}
		if !keep {
			continue
		}
		vals := make([]any, len(q.Columns))
		for i, c := range q.Columns {
			if c == k.Alias {
				vals[i] = u.String()
			} else {
				vals[i] = r[c]
			}
		}
		out = append(out, vals)
	}
	return out, nil
}

func isStringType(t string) bool {
	switch strings.ToLower(t) {
	case "", "string", "text":
		return true
	}
	return false
}

// scanKVS collects the uuids of a label: a scan of the reverse index for PrimaryEq or PrimaryRange, otherwise a
// scan of every entity key of the label. Ids from a range come in value order and are sorted. mode scan reads
// the whole index of the condition's property instead of its range, and mode off always scans the entity keys.
func scanKVS(ctx context.Context, kv conn.KV, k *stores.KVSQuery, mode stores.KVIndex) ([]id.UUID, error) {
	start, limit, index := indexBounds(k)
	if index && mode == stores.KVIndexScan {
		start, limit = conn.PrefixRange(indexPropPrefix(k.Label, indexProp(k)))
	}
	if index && mode == stores.KVIndexOff {
		index = false
	}
	if !index {
		start, limit = conn.PrefixRange([]byte(k.Label + codec.Sep))
	}
	var out []id.UUID
	if bytes.Compare(start, limit) >= 0 {
		return out, nil
	}
	seen := map[id.UUID]bool{}
	n := 0
	if st := statsFrom(ctx); st != nil {
		defer func() { st.scanKeys.Add(int64(n)) }()
	}
	err := kv.Scan(start, limit, func(key, _ []byte) error {
		if n++; n%4096 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		var u id.UUID
		if index {
			u = codec.IndexKeyUUID(key)
		} else if _, ku, _, ok := codec.ParseEntityKey(key); ok {
			u = ku
		}
		if !u.Empty() && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
		return nil
	})
	if index && (k.PrimaryEq == nil || mode == stores.KVIndexScan) {
		slices.SortFunc(out, id.Compare)
	}
	return out, err
}

// indexProp is the property of PrimaryEq or PrimaryRange.
func indexProp(k *stores.KVSQuery) string {
	if k.PrimaryEq != nil {
		return k.PrimaryEq.Prop
	}
	return k.PrimaryRange.Prop
}

// indexBounds returns the key range [start, limit) of the reverse index that holds the entities matching
// PrimaryEq or PrimaryRange (ok=false when there is neither or a value cannot be encoded).
// Index keys are prefix <value> Sep <uuid>, and Sep (0x00) is the smallest byte, so for a value v:
// keys with values >= v start at prefix+v, and keys with values <= v end before the end of prefix+v+Sep.
func indexBounds(k *stores.KVSQuery) (start, limit []byte, ok bool) {
	enc := func(prop string, v any) []byte {
		if t := k.Types[prop]; t != "" {
			b, err := indexValue(v, t)
			if err != nil {
				return nil
			}
			return b
		}
		switch x := v.(type) {
		case int64:
			return codec.EncodeInt(x)
		case string:
			return []byte(x)
		}
		return nil
	}
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	sep := []byte(codec.Sep)
	if eq := k.PrimaryEq; eq != nil {
		vb := enc(eq.Prop, eq.Value)
		if vb == nil {
			return nil, nil, false
		}
		start, limit = conn.PrefixRange(join(indexPropPrefix(k.Label, eq.Prop), vb, sep))
		return start, limit, true
	}
	r := k.PrimaryRange
	if r == nil {
		return nil, nil, false
	}
	p := indexPropPrefix(k.Label, r.Prop)
	start, limit = conn.PrefixRange(p)
	if r.Lo != nil {
		vb := enc(r.Prop, r.Lo)
		if vb == nil {
			return nil, nil, false
		}
		if r.LoIncl {
			start = join(p, vb)
		} else {
			_, start = conn.PrefixRange(join(p, vb, sep))
		}
	}
	if r.Hi != nil {
		vb := enc(r.Prop, r.Hi)
		if vb == nil {
			return nil, nil, false
		}
		if r.HiIncl {
			_, limit = conn.PrefixRange(join(p, vb, sep))
		} else {
			limit = join(p, vb)
		}
	}
	return start, limit, true
}

// indexValue encodes v as the reverse index holds values of type typ (converted as the migration converts them).
func indexValue(v any, typ string) ([]byte, error) {
	n, err := codec.ParseToNative(v, typ)
	if err != nil {
		return nil, err
	}
	return codec.EncodeForKVS(n, typ)
}

// indexPropPrefix is the prefix of the reverse-index keys of one property of a label.
func indexPropPrefix(label, prop string) []byte {
	return []byte("index" + codec.Sep + label + codec.Sep + prop + codec.Sep)
}

// DB is a key-value database (LevelDB or RocksDB behind conn.KV). It cannot join a shipped table.
type DB struct {
	K kind.Kind
}

var exprRules = stores.ExprRules{IsNull: true}

func (d DB) Kind() kind.Kind         { return d.K }
func (DB) CanExpress(e ir.Expr) bool { return exprRules.Expressible(e) }
func (DB) CanAbsorb(ir.Node) bool    { return false }
func (DB) Compile(q *ir.StoreQuery, types stores.TypeFn) (*stores.Query, error) {
	return lowerKVS(q, types)
}
func (DB) Stream(ctx context.Context, reg *conn.Registry, q *stores.Query, in []stores.Key, emit func([]any) error) error {
	return streamKVS(ctx, reg, q, in, emit)
}

// CacheCounters reads the store's read counters (conn.ReadCounter; stores.CacheCounter). The store is in this
// process, so the counters include only its calls.
func (d DB) CacheCounters(_ context.Context, reg *conn.Registry) (map[string]int64, error) {
	kv, ok := reg.KV(d.K)
	if !ok {
		return nil, fmt.Errorf("executor: %s not connected", d.K)
	}
	rc, ok := kv.(conn.ReadCounter)
	if !ok {
		return map[string]int64{}, nil
	}
	return rc.ReadCounters()
}

// CacheSummary: block cache hits and misses (RocksDB) and bytes read from table files.
func (DB) CacheSummary(d map[string]int64) (hits, misses, readBytes int64) {
	return d["block_cache_hit"], d["block_cache_miss"], d["read_bytes"]
}
