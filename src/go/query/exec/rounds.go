package exec

// rounds.go: a variable-length expansion run in rounds of up to K hops (physical.RoundExpand, PathRounds).
//
// Each round sends one Neo4j query from the distinct frontier nodes (shared by the input rows), reads the values
// the conditions and rules need, and extends every frontier partial path by the round's paths in order of length.
// A round's inner nodes and relationships are checked with the conditions Neo4j did not check; a round's end is
// checked with every node condition before a path continues through it (it becomes an inner node). Only ends at
// exactly K hops continue: shorter ones are covered by the longer paths of the same round.
//
// With mergeable rules a row keeps, per node and rule key, the partial paths no other one dominates (Better), and
// processes them by length, so the first path that reaches a node is a shortest one. Otherwise every partial path
// is kept and relationships are not repeated across rounds (Cypher's paths).

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"polystore_database/src/go/base/id"
	"polystore_database/src/go/query/eval"
	"polystore_database/src/go/query/exec/rounds"
	"polystore_database/src/go/query/ir"
	"polystore_database/src/go/query/physical"
	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores"
)

// roundMemo keeps the element values and condition results of one RoundExpand during a run (shared by batches).
type roundMemo struct {
	mu     sync.Mutex
	vals   [2]map[id.UUID]map[string]any // per part (nodes, rels): values by property, present once fetched
	inner  map[id.UUID]bool              // node meets the conditions Neo4j does not check (a round's inner node)
	cont   map[id.UUID]bool              // node meets every node condition (a path continues through it)
	rel    map[id.UUID]bool              // relationship meets the conditions Neo4j does not check
	chunks map[[2]int]*physical.StoreQuery
	calls  int
}

func (e *Executor) roundMemo(x *physical.RoundExpand) *roundMemo {
	e.mu.Lock()
	defer e.mu.Unlock()
	m, ok := e.rmemos[x]
	if !ok {
		m = &roundMemo{vals: [2]map[id.UUID]map[string]any{{}, {}}, inner: map[id.UUID]bool{}, cont: map[id.UUID]bool{},
			rel: map[id.UUID]bool{}, chunks: map[[2]int]*physical.StoreQuery{}}
		e.rmemos[x] = m
	}
	return m
}

func partIndex(p ir.SegPart) int {
	if p == ir.SegRels {
		return 1
	}
	return 0
}

// rpath is a partial path of an input row: its last node, rule state and length, and the round segment that
// reached it from prev (nil at the start).
type rpath struct {
	row  int
	node id.UUID
	st   []any
	dist int
	prev *rpath
	seg  *chunkPath
}

// path returns the nodes after the start (the last one included) and the relationships.
func (p *rpath) path() (nodes, rels []id.UUID) {
	var chain []*rpath
	for q := p; q.prev != nil; q = q.prev {
		chain = append(chain, q)
	}
	for i := len(chain) - 1; i >= 0; i-- {
		q := chain[i]
		nodes = append(append(nodes, q.seg.nodes...), q.node)
		rels = append(rels, q.seg.rels...)
	}
	return nodes, rels
}

// usesAny reports whether the path uses one of rels.
func (p *rpath) usesAny(rels []id.UUID) bool {
	for q := p; q.prev != nil; q = q.prev {
		for _, r := range q.seg.rels {
			if slices.Contains(rels, r) {
				return true
			}
		}
	}
	return false
}

// chunkPath is one path of a round query: the round's inner nodes, its relationships and its end.
type chunkPath struct {
	nodes, rels []id.UUID
	to          id.UUID
}

type stateKey struct {
	node id.UUID
	key  string
}

// rowRun is the search state of one input row (one side of it in a bidirectional search).
type rowRun struct {
	visited map[stateKey][]*rpath
	byNode  map[id.UUID][]*rpath // bidirectional: the kept partial paths per node (to meet the other side)
	emitted map[id.UUID]bool
	target  id.UUID
	count   int
	stop    bool // stop_on matched in this round
	done    bool
}

// roundRun is one call of a RoundExpand.
type roundRun struct {
	e     *Executor
	x     *physical.RoundExpand
	m     *roundMemo
	rules rounds.Set
	merge bool
	call  int
	in    []Row
	out   []Row
	round int
}

func (e *Executor) roundExpand(x *physical.RoundExpand, in []Row) ([]Row, error) {
	rules, err := rounds.NewSet(x.Config.Rules)
	if err != nil {
		return nil, err
	}
	m := e.roundMemo(x)
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.mu.Unlock()
	rx := &roundRun{e: e, x: x, m: m, rules: rules, merge: x.Config.Mergeable(), call: call, in: in}
	if x.IntoCol != "" && x.Config.Bidirectional {
		err = rx.bidirectional()
	} else {
		err = rx.oneSided()
	}
	if err != nil {
		return nil, err
	}
	return rx.out, nil
}

// ---- values and conditions ----

// fetch reads the values of the elements not read yet, counting them and their time in rm (when not nil).
func (rx *roundRun) fetch(part ir.SegPart, us []id.UUID, rm *result.RoundMetric) error {
	var fs []*physical.ListFetch
	for _, f := range rx.x.Fetches {
		if f.Part == part {
			fs = append(fs, f)
		}
	}
	if len(fs) == 0 {
		return nil
	}
	tbl := rx.m.vals[partIndex(part)]
	var todo []id.UUID
	seen := map[id.UUID]bool{}
	rx.m.mu.Lock()
	for _, u := range us {
		if _, ok := tbl[u]; !ok && !u.Empty() && !seen[u] {
			seen[u] = true
			todo = append(todo, u)
		}
	}
	rx.m.mu.Unlock()
	if len(todo) == 0 {
		return nil
	}
	got := make(map[id.UUID]map[string]any, len(todo))
	keys := make([]Key, len(todo))
	for i, u := range todo {
		got[u] = map[string]any{}
		keys[i] = Key{u}
	}
	for _, f := range fs {
		start := time.Now()
		vs, err := rx.e.fetchValues(rx.x, f, keys)
		if err != nil {
			return err
		}
		if rm != nil {
			d, st := time.Since(start), f.Store.String()
			rm.Fetched[st] += len(vs)
			rm.Fetch += d
			rm.FetchBy[st] += d
		}
		for u, v := range vs {
			if r, ok := got[u]; ok && v != nil {
				r[f.Prop] = v
			}
		}
	}
	rx.m.mu.Lock()
	for u, r := range got {
		tbl[u] = r
	}
	rx.m.mu.Unlock()
	return nil
}

func (rx *roundRun) elem(part ir.SegPart, u id.UUID) rounds.Elem {
	rx.m.mu.Lock()
	defer rx.m.mu.Unlock()
	return rounds.Elem{ID: u, Vals: rx.m.vals[partIndex(part)][u]}
}

const (
	checkInner = iota // a round's inner node: the node conditions on values outside Neo4j
	checkCont         // a node a path continues through: every node condition
	checkRel          // a relationship: the conditions on values outside Neo4j
)

func (rx *roundRun) check(what int, u id.UUID) (bool, error) {
	var (
		memo  map[id.UUID]bool
		preds []ir.Expr
		part  = ir.SegNodes
		col   = physical.RoundNode
	)
	switch what {
	case checkInner:
		memo = rx.m.inner
		for i, p := range rx.x.NodePreds {
			if rx.x.NodeOff[i] {
				preds = append(preds, p)
			}
		}
	case checkCont:
		memo, preds = rx.m.cont, rx.x.NodePreds
	case checkRel:
		memo, preds, part, col = rx.m.rel, rx.x.RelPreds, ir.SegRels, physical.RoundRel
	}
	if len(preds) == 0 {
		return true, nil
	}
	rx.m.mu.Lock()
	pass, ok := memo[u]
	rx.m.mu.Unlock()
	if ok {
		return pass, nil
	}
	vals := rx.elem(part, u).Vals
	r := Row{}
	for _, p := range preds {
		for _, c := range ir.Columns(p) {
			r[c] = vals[strings.TrimPrefix(c, col+".")] // nil when the element has no value
		}
	}
	pass = true
	for _, p := range preds {
		v, err := eval.Eval(p, r)
		if err != nil {
			return false, err
		}
		if !eval.Truthy(v) {
			pass = false
			break
		}
	}
	rx.m.mu.Lock()
	memo[u] = pass
	rx.m.mu.Unlock()
	return pass, nil
}

// ---- rounds ----

// kFor is the round's hop count (adaptive_k: by the number of distinct frontier nodes).
func (rx *roundRun) kFor(frontier []*rpath) int {
	for _, f := range rx.x.Config.Frontier {
		if f.Kind == "adaptive_k" {
			if len(distinctNodes(frontier)) <= f.Threshold {
				return f.MaxK
			}
			return f.MinK
		}
	}
	return rx.x.Config.K
}

func distinctNodes(ps []*rpath) []id.UUID {
	var out []id.UUID
	seen := map[id.UUID]bool{}
	for _, p := range ps {
		if !seen[p.node] {
			seen[p.node] = true
			out = append(out, p.node)
		}
	}
	return out
}

// excluded is the id set a round query keeps out of its paths (physical.Exclusion), for a round of k hops from
// frontier; kept gives an input row's kept partial paths and how many hops the frontier is from its start.
func (rx *roundRun) excluded(frontier []*rpath, k int, kept func(row int) (map[stateKey][]*rpath, int)) []id.UUID {
	switch rx.x.Exclude {
	case physical.ExcludeVisited:
		return rx.visitedAll(frontier, k, kept)
	case physical.ExcludePrefixNodes:
		return onEvery(frontier, false)
	case physical.ExcludePrefixRels:
		return onEvery(frontier, true)
	}
	return nil
}

// visitedAll is the nodes every row of the frontier has reached. A round path that repeats a relationship of a
// partial path walks back along it to nodes reached in the last k hops; when every condition is checked during an
// undirected expansion, a round path cannot come back to an older node in k hops, so only those are needed.
func (rx *roundRun) visitedAll(frontier []*rpath, k int, kept func(row int) (map[stateKey][]*rpath, int)) []id.UUID {
	var rows []int
	isRow := map[int]bool{}
	for _, p := range frontier {
		if !isRow[p.row] {
			isRow[p.row] = true
			rows = append(rows, p.row)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	reached := func(row int) map[id.UUID]int { // node -> hops of its first visit
		ps, _ := kept(row)
		out := make(map[id.UUID]int, len(ps))
		for sk, set := range ps {
			for _, p := range set {
				if d, ok := out[sk.node]; !ok || p.dist < d {
					out[sk.node] = p.dist
				}
			}
		}
		return out
	}
	_, dist := kept(rows[0])
	low := 0
	if rx.window() {
		low = dist - k
	}
	var out []id.UUID
	for u, d := range reached(rows[0]) {
		if d >= low {
			out = append(out, u)
		}
	}
	for _, r := range rows[1:] {
		in := reached(r)
		out = slices.DeleteFunc(out, func(u id.UUID) bool { _, ok := in[u]; return !ok })
	}
	slices.SortFunc(out, id.Compare)
	return out
}

// window reports whether every condition is checked during an undirected expansion (see visitedAll).
func (rx *roundRun) window() bool {
	if rx.x.Op.Dir != ir.Both || len(rx.x.RelPreds) > 0 {
		return false
	}
	for _, off := range rx.x.NodeOff {
		if off {
			return false
		}
	}
	for _, f := range rx.x.Config.Frontier {
		if f.Kind == "top_n" { // a node left out of the frontier may lie on a shorter way back
			return false
		}
	}
	return true
}

// onEvery is the nodes (or relationships) on every frontier partial path: a round path entering one makes a
// cycle in every partial path it extends (or repeats one of its relationships).
func onEvery(frontier []*rpath, rels bool) []id.UUID {
	var common map[id.UUID]bool
	for _, p := range frontier {
		on := map[id.UUID]bool{}
		for q := p; q != nil; q = q.prev {
			if !rels {
				on[q.node] = true
			}
			if q.seg != nil {
				es := q.seg.nodes
				if rels {
					es = q.seg.rels
				}
				for _, u := range es {
					on[u] = true
				}
			}
		}
		if common == nil {
			common = on
		} else {
			for u := range common {
				if !on[u] {
					delete(common, u)
				}
			}
		}
		if len(common) == 0 {
			return nil
		}
	}
	out := make([]id.UUID, 0, len(common))
	for u := range common {
		out = append(out, u)
	}
	slices.SortFunc(out, id.Compare)
	return out
}

// lowerRound compiles the round query with the excluded set bound (a new query each round).
func (rx *roundRun) lowerRound(q *physical.StoreQuery, excl []id.UUID) (*stores.Query, error) {
	if rx.x.Exclude == physical.ExcludeNone {
		return rx.e.lower(q)
	}
	set := ir.NewIDSet(excl)
	bind := func(e ir.Expr) ir.Expr {
		if s, ok := e.(*ir.InSet); ok && s.Set == physical.RoundSeen {
			cp := *s
			cp.Bound = set
			return &cp
		}
		return e
	}
	v := *q.Ops.(*ir.VarLengthExpand)
	v.SegPreds = slices.Clone(v.SegPreds)
	for i := range v.SegPreds {
		v.SegPreds[i].Pred = ir.Transform(v.SegPreds[i].Pred, bind)
	}
	bq := *q
	bq.Ops = &v
	return compileStoreQuery(&bq, rx.e.types, rx.e.compile)
}

// expand runs the round query from the frontier's distinct nodes, keeping excl out of its paths, and returns the
// round paths per start node, by length (index length-1), after reading the values of their elements.
func (rx *roundRun) expand(k int, back bool, frontier []*rpath, excl []id.UUID, rm *result.RoundMetric) (map[id.UUID][][]*chunkPath, error) {
	nodes := distinctNodes(frontier)
	rm.K, rm.Frontier, rm.Nodes, rm.Excluded = k, len(frontier), len(nodes), len(excl)
	rx.m.mu.Lock()
	ck := [2]int{k, 0}
	if back {
		ck[1] = 1
	}
	q, ok := rx.m.chunks[ck]
	if !ok {
		q = rx.x.ChunkQuery(k, back)
		rx.m.chunks[ck] = q
	}
	rx.m.mu.Unlock()
	nq, err := rx.lowerRound(q, excl)
	if err != nil {
		return nil, err
	}
	keys := make([]Key, len(nodes))
	for i, u := range nodes {
		keys[i] = Key{u}
	}
	start := time.Now()
	tuples, err := rx.e.run(rx.x, nq, keys)
	if err != nil {
		return nil, err
	}
	rm.Graph += time.Since(start)
	// Read the tuples by position (a Row per path would cost a map each) and collect the distinct elements.
	pos := map[string]int{}
	for i, c := range nq.Columns {
		pos[c] = i
	}
	fi, ok1 := pos[physical.StepFrom]
	si, ok2 := pos[ir.SegColumn(physical.RoundSeg)]
	ti, ok3 := pos[physical.StepTo]
	if !ok1 || !ok2 || !ok3 {
		return nil, fmt.Errorf("rounds: the round query returns %v", nq.Columns)
	}
	byFrom := map[id.UUID][][]*chunkPath{}
	var ns, rs []id.UUID
	seenN, seenR := map[id.UUID]bool{}, map[id.UUID]bool{}
	for _, t := range tuples {
		from, _ := t[fi].(id.UUID)
		to, _ := t[ti].(id.UUID)
		seg, _ := t[si].(*ListVal)
		if from.Empty() || to.Empty() || seg == nil || len(seg.Rels) == 0 || len(seg.Rels) > k {
			continue
		}
		c := &chunkPath{nodes: seg.Nodes, rels: seg.Rels, to: to}
		ls := byFrom[from]
		for len(ls) < len(c.rels) {
			ls = append(ls, nil)
		}
		ls[len(c.rels)-1] = append(ls[len(c.rels)-1], c)
		byFrom[from] = ls
		for i := 0; i <= len(seg.Nodes); i++ {
			u := to
			if i < len(seg.Nodes) {
				u = seg.Nodes[i]
			}
			if !seenN[u] {
				seenN[u] = true
				ns = append(ns, u)
			}
		}
		for _, u := range seg.Rels {
			if !seenR[u] {
				seenR[u] = true
				rs = append(rs, u)
			}
		}
	}
	rm.Paths = len(tuples)
	rm.Fetched, rm.FetchBy = map[string]int{}, map[string]time.Duration{}
	if err := rx.fetch(ir.SegNodes, ns, rm); err != nil {
		return nil, err
	}
	if err := rx.fetch(ir.SegRels, rs, rm); err != nil {
		return nil, err
	}
	return byFrom, nil
}

// extend extends p by a round path, or returns nil when the conditions or rules drop it.
func (rx *roundRun) extend(p *rpath, c *chunkPath, back bool) (*rpath, error) {
	for _, r := range c.rels {
		if ok, err := rx.check(checkRel, r); err != nil || !ok {
			return nil, err
		}
	}
	for _, n := range c.nodes {
		what := checkInner
		if n == p.node {
			what = checkCont // the round query exempts its start from the conditions on every node (End)
		}
		if ok, err := rx.check(what, n); err != nil || !ok {
			return nil, err
		}
	}
	if !rx.merge && p.usesAny(c.rels) {
		return nil, nil
	}
	st := p.st
	if len(rx.rules) > 0 {
		for i, r := range c.rels {
			node := c.to
			if i < len(c.nodes) {
				node = c.nodes[i]
			}
			var ok bool
			if back {
				st, ok = rx.rules.StepBack(st, rx.elem(ir.SegRels, r), rx.elem(ir.SegNodes, node))
			} else {
				st, ok = rx.rules.Step(st, rx.elem(ir.SegRels, r), rx.elem(ir.SegNodes, node))
			}
			if !ok {
				return nil, nil
			}
		}
	}
	return &rpath{row: p.row, node: c.to, st: st, dist: p.dist + len(c.rels), prev: p, seg: c}, nil
}

// visit adds a merged partial path to the row's kept ones; false when a kept one dominates it.
func (rx *roundRun) visit(rr *rowRun, p *rpath) bool {
	k := stateKey{p.node, rx.rules.Key(p.st)}
	set := rr.visited[k]
	for _, q := range set {
		if rx.rules.Better(q.st, p.st) {
			return false
		}
	}
	kept := make([]*rpath, 0, len(set)+1)
	for _, q := range set {
		if !rx.rules.Better(p.st, q.st) {
			kept = append(kept, q)
		}
	}
	rr.visited[k] = append(kept, p)
	if rr.byNode != nil {
		rr.byNode[p.node] = append(rr.byNode[p.node], p)
	}
	return true
}

// emitRow appends the output row of an input row with end `to` and the full path's nodes after the start (the
// end included) and relationships.
func (rx *roundRun) emitRow(row int, to id.UUID, nodes, rels []id.UUID) {
	nr := rx.in[row].Clone()
	nr[rx.x.Op.To] = to
	if rx.x.EmitSeg {
		inner := []id.UUID{}
		if len(nodes) > 0 {
			inner = slices.Clone(nodes[:len(nodes)-1])
		}
		nr[ir.SegColumn(rx.x.Op.Seg)] = &ListVal{Nodes: inner, Rels: slices.Clone(rels)}
	}
	rx.out = append(rx.out, nr)
}

func (rx *roundRun) limit() int {
	for _, f := range rx.x.Config.Frontier {
		if f.Kind == "limit" {
			return f.N
		}
	}
	return 0
}

// emit outputs p's end when it is a result.
func (rx *roundRun) emit(rr *rowRun, p *rpath) {
	if rr.done || p.dist < rx.x.Op.Range.Min || (!rr.target.Empty() && p.node != rr.target) || !rx.rules.Accept(p.st) {
		return
	}
	if rx.x.Config.Output != "paths" {
		if rr.emitted[p.node] {
			return
		}
		rr.emitted[p.node] = true
	}
	nodes, rels := p.path()
	rx.emitRow(p.row, p.node, nodes, rels)
	rr.count++
	if n := rx.limit(); n > 0 && rr.count >= n {
		rr.done = true
	}
	if !rr.target.Empty() && rx.x.Config.Output != "paths" {
		rr.done = true // the bound end is reached (the first time is a shortest path)
	}
}

// stopsOn reports whether node u matches a stop_on operation.
func (rx *roundRun) stopsOn(u id.UUID) bool {
	for _, f := range rx.x.Config.Frontier {
		if f.Kind == "stop_on" && rounds.Cmp(rx.elem(ir.SegNodes, u).Vals[f.Prop], f.Op, f.Value) {
			return true
		}
	}
	return false
}

// topN keeps the N partial paths of each row whose last nodes rank first.
func (rx *roundRun) topN(next []*rpath) []*rpath {
	for _, f := range rx.x.Config.Frontier {
		if f.Kind != "top_n" {
			continue
		}
		val := func(p *rpath) any { return rx.elem(ir.SegNodes, p.node).Vals[f.Prop] }
		byRow := map[int][]*rpath{}
		var order []int
		for _, p := range next {
			if _, ok := byRow[p.row]; !ok {
				order = append(order, p.row)
			}
			byRow[p.row] = append(byRow[p.row], p)
		}
		next = next[:0:0]
		for _, row := range order {
			ps := byRow[row]
			slices.SortStableFunc(ps, func(a, b *rpath) int {
				va, vb := val(a), val(b)
				switch {
				case va == nil && vb == nil:
					return 0
				case va == nil:
					return 1
				case vb == nil:
					return -1
				}
				less, greater := rounds.Cmp(va, "<", vb), rounds.Cmp(va, ">", vb)
				if f.Order == "asc" {
					less, greater = greater, less
				}
				switch {
				case greater:
					return -1
				case less:
					return 1
				}
				return 0
			})
			if len(ps) > f.N {
				ps = ps[:f.N]
			}
			next = append(next, ps...)
		}
	}
	return next
}

func (rx *roundRun) record(rm result.RoundMetric, start time.Time) {
	rm.Call = rx.call
	rm.Duration = time.Since(start)
	rx.e.recordRound(rx.x, rm)
}

// sameEnds handles a row whose two bound ends are the same node: merged walks cannot tell Cypher's cycles back to
// the start, so it is an error unless a filter above drops the row.
func (rx *roundRun) sameEnds() error {
	if rx.merge && !rx.x.ExcludesStart {
		return fmt.Errorf("rounds: a row binds both ends to the same node; add WHERE %s <> %s", rx.x.Op.From, rx.x.IntoCol)
	}
	return nil
}

// ---- one-sided search ----

func (rx *roundRun) oneSided() error {
	op := rx.x.Op
	rows := make([]*rowRun, len(rx.in))
	var starts []id.UUID
	for _, r := range rx.in {
		if u, ok := r[op.From].(id.UUID); ok && !u.Empty() {
			starts = append(starts, u)
		}
	}
	if err := rx.fetch(ir.SegNodes, starts, nil); err != nil {
		return err
	}
	var frontier []*rpath
	for i, r := range rx.in {
		u, ok := r[op.From].(id.UUID)
		if !ok || u.Empty() {
			continue
		}
		rr := &rowRun{visited: map[stateKey][]*rpath{}, emitted: map[id.UUID]bool{}}
		if rx.x.IntoCol != "" {
			t, _ := r[rx.x.IntoCol].(id.UUID)
			if t.Empty() {
				continue
			}
			if t == u && rx.merge {
				if err := rx.sameEnds(); err != nil {
					return err
				}
				continue
			}
			rr.target = t
		}
		st, ok := rx.rules.Init(rx.elem(ir.SegNodes, u))
		if !ok {
			continue
		}
		p := &rpath{row: i, node: u, st: st}
		rows[i] = rr
		if rx.merge {
			rx.visit(rr, p)
		} else {
			rx.emit(rr, p) // a minimum of 0 hops
		}
		if !rr.done {
			frontier = append(frontier, p)
		}
	}
	dist := 0
	for len(frontier) > 0 {
		k := rx.kFor(frontier)
		if max := op.Range.Max; max >= 0 {
			if dist >= max {
				break
			}
			k = min(k, max-dist)
		}
		rx.round++
		start := time.Now()
		rm := result.RoundMetric{Round: rx.round, Side: "forward"}
		emitted := len(rx.out)
		excl := rx.excluded(frontier, k, func(row int) (map[stateKey][]*rpath, int) { return rows[row].visited, dist })
		byFrom, err := rx.expand(k, false, frontier, excl, &rm)
		if err != nil {
			return err
		}
		var next []*rpath
		for j := 1; j <= k; j++ {
			for _, p := range frontier {
				rr := rows[p.row]
				ls := byFrom[p.node]
				if rr.done || len(ls) < j {
					continue
				}
				for _, c := range ls[j-1] {
					if rr.done {
						break
					}
					np, err := rx.extend(p, c, false)
					if err != nil {
						return err
					}
					if np == nil || (rx.merge && !rx.visit(rr, np)) {
						continue
					}
					if rx.stopsOn(np.node) {
						rr.stop = true
					}
					rx.emit(rr, np)
					if j < k || (op.Range.Max >= 0 && np.dist >= op.Range.Max) {
						continue
					}
					if ok, err := rx.check(checkCont, np.node); err != nil {
						return err
					} else if ok {
						next = append(next, np)
					}
				}
			}
		}
		kept := next[:0]
		for _, p := range next {
			if rr := rows[p.row]; !rr.done && !rr.stop {
				kept = append(kept, p)
			}
		}
		next = rx.topN(kept)
		for _, rr := range rows {
			if rr != nil && rr.stop {
				rr.done = true
			}
		}
		rm.Kept, rm.Ends = len(next), len(rx.out)-emitted
		rx.record(rm, start)
		frontier = next
		dist += k
	}
	return nil
}

// ---- bidirectional search ----

// biRow is one input row of a bidirectional search: a side from each bound end.
type biRow struct {
	side     [2]*rowRun // forward from From, backward from IntoCol
	from, to id.UUID
	best     int
	bestF    *rpath
	bestB    *rpath
	radius   [2]int
	done     bool
}

func (rx *roundRun) bidirectional() error {
	op := rx.x.Op
	var ends []id.UUID
	for _, r := range rx.in {
		for _, c := range []string{op.From, rx.x.IntoCol} {
			if u, ok := r[c].(id.UUID); ok && !u.Empty() {
				ends = append(ends, u)
			}
		}
	}
	if err := rx.fetch(ir.SegNodes, ends, nil); err != nil {
		return err
	}
	rows := make([]*biRow, len(rx.in))
	var frontier [2][]*rpath
	for i, r := range rx.in {
		f, _ := r[op.From].(id.UUID)
		t, _ := r[rx.x.IntoCol].(id.UUID)
		if f.Empty() || t.Empty() {
			continue
		}
		if f == t {
			if err := rx.sameEnds(); err != nil {
				return err
			}
			continue
		}
		sf, ok := rx.rules.Init(rx.elem(ir.SegNodes, f))
		if !ok {
			continue
		}
		sb, ok := rx.rules.InitBack(rx.elem(ir.SegNodes, t), rx.elem(ir.SegNodes, f))
		if !ok {
			continue
		}
		b := &biRow{from: f, to: t, best: -1}
		for s := range b.side {
			b.side[s] = &rowRun{visited: map[stateKey][]*rpath{}, byNode: map[id.UUID][]*rpath{}}
		}
		rows[i] = b
		pf, pb := &rpath{row: i, node: f, st: sf}, &rpath{row: i, node: t, st: sb}
		rx.visit(b.side[0], pf)
		rx.visit(b.side[1], pb)
		frontier[0] = append(frontier[0], pf)
		frontier[1] = append(frontier[1], pb)
	}
	for {
		var active [2][]*rpath
		for s := range frontier {
			for _, p := range frontier[s] {
				if !rows[p.row].done {
					active[s] = append(active[s], p)
				}
			}
		}
		if len(active[0]) == 0 && len(active[1]) == 0 {
			break
		}
		s := 0
		if len(active[0]) == 0 || (len(active[1]) > 0 && len(distinctNodes(active[1])) < len(distinctNodes(active[0]))) {
			s = 1
		}
		k := rx.kFor(active[s])
		rx.round++
		start := time.Now()
		rm := result.RoundMetric{Round: rx.round, Side: [2]string{"forward", "backward"}[s]}
		emitted := len(rx.out)
		// Bound the round by the length left (rows with no room left are finished).
		if max := op.Range.Max; max >= 0 {
			room := -1
			live := active[s][:0:0]
			for _, p := range active[s] {
				b := rows[p.row]
				r := max - b.radius[0] - b.radius[1]
				if r <= 0 {
					rx.finish(b)
					continue
				}
				live = append(live, p)
				if room < 0 || r < room {
					room = r
				}
			}
			if active[s] = live; len(live) == 0 {
				continue
			}
			k = min(k, room)
		}
		excl := rx.excluded(active[s], k, func(row int) (map[stateKey][]*rpath, int) {
			return rows[row].side[s].visited, rows[row].radius[s]
		})
		byFrom, err := rx.expand(k, s == 1, active[s], excl, &rm)
		if err != nil {
			return err
		}
		var next []*rpath
		for j := 1; j <= k; j++ {
			for _, p := range active[s] {
				b := rows[p.row]
				ls := byFrom[p.node]
				if b.done || len(ls) < j {
					continue
				}
				for _, c := range ls[j-1] {
					np, err := rx.extend(p, c, s == 1)
					if err != nil {
						return err
					}
					if np == nil || !rx.visit(b.side[s], np) {
						continue
					}
					if err := rx.meet(b, s, np); err != nil {
						return err
					}
					if j < k {
						continue
					}
					if ok, err := rx.check(checkCont, np.node); err != nil {
						return err
					} else if ok {
						next = append(next, np)
					}
				}
			}
		}
		hasNext := map[int]bool{}
		for _, p := range next {
			hasNext[p.row] = true
		}
		seen := map[int]bool{}
		for _, p := range active[s] {
			b := rows[p.row]
			if b.done || seen[p.row] {
				continue
			}
			seen[p.row] = true
			b.radius[s] += k
			switch {
			case b.best >= 0 && (rx.x.Config.Output == "ends" || b.best <= b.radius[0]+b.radius[1]):
				rx.finish(b)
			case !hasNext[p.row]:
				rx.finish(b) // this side has no more paths: every meeting is found
			}
		}
		var kept []*rpath
		for _, p := range next {
			if !rows[p.row].done {
				kept = append(kept, p)
			}
		}
		frontier[s] = kept
		rm.Kept, rm.Ends = len(kept), len(rx.out)-emitted
		rx.record(rm, start)
	}
	return nil
}

// meet joins a new partial path on side s with the other side's paths at the same node.
func (rx *roundRun) meet(b *biRow, s int, np *rpath) error {
	other := b.side[1-s].byNode[np.node]
	if len(other) == 0 {
		return nil
	}
	if np.node != b.from && np.node != b.to {
		if ok, err := rx.check(checkCont, np.node); err != nil || !ok {
			return err
		}
	}
	meet := rx.elem(ir.SegNodes, np.node)
	for _, q := range other {
		f, bk := np, q
		if s == 1 {
			f, bk = q, np
		}
		l := f.dist + bk.dist
		if l < 1 || (rx.x.Op.Range.Max >= 0 && l > rx.x.Op.Range.Max) {
			continue
		}
		if !rx.rules.Join(f.st, bk.st, meet) {
			continue
		}
		if b.best < 0 || l < b.best {
			b.best, b.bestF, b.bestB = l, f, bk
		}
	}
	return nil
}

// finish ends a row and outputs its result.
func (rx *roundRun) finish(b *biRow) {
	if b.done {
		return
	}
	b.done = true
	if b.best < 0 {
		return
	}
	fn, fr := b.bestF.path()
	bn, br := b.bestB.path()
	nodes := slices.Clone(fn)
	if b.bestB.dist > 0 {
		for i := len(bn) - 2; i >= 0; i-- {
			nodes = append(nodes, bn[i])
		}
		nodes = append(nodes, b.to)
	}
	rels := slices.Clone(fr)
	for i := len(br) - 1; i >= 0; i-- {
		rels = append(rels, br[i])
	}
	rx.emitRow(b.bestF.row, b.to, nodes, rels)
}
