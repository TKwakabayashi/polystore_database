package exec

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"polystore_database/src/go/base/id"
	"polystore_database/src/go/query/exec/rounds"
	"polystore_database/src/go/query/ir"
	"polystore_database/src/go/query/physical"
)

func roundsPlan(strategy physical.PathStrategy, cfg *physical.RoundsConfig) PlanOptions {
	o := tPlan()
	o.Physical.PathPredicates = strategy
	o.Physical.Rounds = cfg
	return o
}

// runRounds plans q as a RoundExpand with cfg and runs it in every model (they must agree).
func runRounds(t *testing.T, g *memGraph, pname, q string, cfg physical.RoundsConfig) []string {
	t.Helper()
	md := placementsFor(t)[pname]
	p, cat, err := Plan(q, map[string]string{"x": "1"}, md, roundsPlan(physical.PathRounds, &cfg))
	if err != nil {
		t.Fatalf("Plan(%q): %v", q, err)
	}
	d := physical.Dump(p)
	if !strings.Contains(d, "RoundExpand") {
		t.Fatalf("no RoundExpand for %q\n%s", q, d)
	}
	var first []string
	ex := New(context.Background(), &memBackend{g: g}, cat.TypeOf, tExec(ModelBulk))
	for i, m := range allModels {
		rows, err := ex.model(m).ExecuteModel(p)
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", m, q, err, d)
		}
		got := canon(OutputRows(p, rows))
		if i == 0 {
			first = got
		} else if strings.Join(got, "\n") != strings.Join(first, "\n") {
			t.Errorf("%s differs from %s for %q\n%v\n%v", m, allModels[0], q, got, first)
		}
	}
	return first
}

func postRows(t *testing.T, g *memGraph, q string) []string {
	t.Helper()
	p, cat, err := Plan(q, map[string]string{"x": "1"}, placementsFor(t)["graph"], roundsPlan(physical.PathPost, nil))
	if err != nil {
		t.Fatalf("Plan(%q): %v", q, err)
	}
	rows, err := New(context.Background(), &memBackend{g: g}, cat.TypeOf, tExec(ModelBulk)).Execute(p)
	if err != nil {
		t.Fatal(err)
	}
	return canon(OutputRows(p, rows))
}

// Segment conditions (A) give Cypher's result for every round size, placement and model.
func TestRoundsMatchPost(t *testing.T) {
	g := socialGraph()
	prev := vectorSize
	vectorSize = 2
	defer func() { vectorSize = prev }()
	cases := []struct {
		name, q string
		cfg     physical.RoundsConfig
	}{
		{"ends", "MATCH p=(a:Person {id: $x})-[:KNOWS*1..3]-(c:Person) WHERE all(n IN nodes(p) WHERE n.firstName <> 'Bob') AND a <> c WITH DISTINCT c RETURN c.id", physical.RoundsConfig{}},
		{"ends_all_starts", "MATCH p=(a:Person)-[:KNOWS*1..3]-(c:Person) WHERE all(n IN nodes(p) WHERE n.lastName <> 'Ono') AND a <> c WITH DISTINCT a, c RETURN a.id, c.id", physical.RoundsConfig{}},
		{"ends_unbounded_out", "MATCH p=(a:Person)-[:KNOWS*]->(c:Person) WHERE all(n IN nodes(p) WHERE n.gender <> 'x') AND a <> c WITH DISTINCT a, c RETURN a.id, c.id", physical.RoundsConfig{}},
		{"ends_rels", "MATCH p=(a:Person)-[:KNOWS*1..4]-(c:Person) WHERE all(r IN relationships(p) WHERE r.creationDate > '2010-06-01T00:00:00Z') AND a <> c WITH DISTINCT a, c RETURN a.id, c.id", physical.RoundsConfig{}},
		{"ends_nodes_rels", "MATCH p=(a:Person)-[:KNOWS*]-(c:Person) WHERE all(n IN nodes(p) WHERE n.firstName <> 'Dee') AND all(r IN relationships(p) WHERE r.creationDate > '2009-06-01T00:00:00Z') AND a <> c WITH DISTINCT a, c RETURN a.id, c.id", physical.RoundsConfig{}},
		{"ends_none", "MATCH p=(a:Person)-[:KNOWS*1..4]->(c:Person) WHERE none(n IN nodes(p) WHERE n.birthday > '1995-01-01') AND a <> c WITH DISTINCT a, c RETURN a.id, c.id", physical.RoundsConfig{}},
		{"distance", "MATCH p=(a:Person)-[:KNOWS*]-(c:Person) WHERE all(n IN nodes(p) WHERE n.lastName <> 'Ono') AND a <> c WITH a, c, length(p) AS len WITH a, c, min(len) AS d RETURN a.id, c.id, d", physical.RoundsConfig{Output: "distance"}},
		{"paths", "MATCH p=(a:Person)-[:KNOWS*1..4]-(c:Person) WHERE all(n IN nodes(p) WHERE n.gender <> 'x') RETURN a.id, c.id, length(p) AS len", physical.RoundsConfig{Output: "paths"}},
		{"paths_min2", "MATCH p=(a:Person {id: $x})-[:KNOWS*2..3]-(c:Person) WHERE all(n IN nodes(p) WHERE n.firstName <> 'Bob') RETURN c.id, nodes(p) AS ns, relationships(p) AS rs", physical.RoundsConfig{Output: "paths"}},
		{"into_ends", "MATCH (a:Person), (b:Person) WHERE a <> b MATCH p=(a)-[:KNOWS*]-(b) WHERE all(n IN nodes(p) WHERE n.gender = 'male') WITH DISTINCT a, b RETURN a.id, b.id", physical.RoundsConfig{}},
		{"into_distance", "MATCH (a:Person), (b:Person) WHERE a <> b MATCH p=(a)-[:KNOWS*]-(b) WHERE all(n IN nodes(p) WHERE n.lastName <> 'Kim') WITH a, b, length(p) AS len WITH a, b, min(len) AS d RETURN a.id, b.id, d", physical.RoundsConfig{Output: "distance"}},
		{"into_bidirectional", "MATCH (a:Person), (b:Person) WHERE a <> b MATCH p=(a)-[:KNOWS*]-(b) WHERE all(n IN nodes(p) WHERE n.lastName <> 'Kim') WITH a, b, length(p) AS len WITH a, b, min(len) AS d RETURN a.id, b.id, d", physical.RoundsConfig{Output: "distance", Bidirectional: true}},
		{"into_bidirectional_out", "MATCH (a:Person), (b:Person) WHERE a <> b MATCH p=(a)-[:KNOWS*1..3]->(b) WITH DISTINCT a, b RETURN a.id, b.id", physical.RoundsConfig{Bidirectional: true}},
		{"adaptive", "MATCH p=(a:Person)-[:KNOWS*]-(c:Person) WHERE all(n IN nodes(p) WHERE n.gender <> 'x') AND a <> c WITH DISTINCT a, c RETURN a.id, c.id",
			physical.RoundsConfig{Frontier: []physical.FrontierSpec{{Kind: "adaptive_k", MinK: 1, MaxK: 3, Threshold: 2}}}},
	}
	for _, c := range cases {
		want := postRows(t, g, c.q)
		if len(want) == 0 {
			t.Fatalf("%s: the reference is empty", c.name)
		}
		for _, k := range []int{1, 2, 3} {
			for _, pname := range []string{"graph", "mixed", "all-document", "all-kvs"} {
				cfg := c.cfg
				if cfg.K == 0 {
					cfg.K = k
				}
				got := runRounds(t, g, pname, c.q, cfg)
				if strings.Join(got, "\n") != strings.Join(want, "\n") {
					t.Errorf("%s k=%d %s\n got: %v\nwant: %v", c.name, k, pname, got, want)
				}
			}
		}
	}
}

// refTrails enumerates every trail (no repeated relationship) of 1..max hops (max < 0: any) between Person
// nodes, with its rule state checked after each hop.
func refTrails(g *memGraph, dir ir.Direction, max int, rules rounds.Set, emit func(a, c id.UUID, hops int, st []any)) {
	elem := func(u id.UUID) rounds.Elem {
		if n, ok := g.nodes[u]; ok {
			return rounds.Elem{ID: u, Vals: n.props}
		}
		return rounds.Elem{ID: u, Vals: g.rels[u].props}
	}
	for _, a := range g.order {
		if !slices.Contains(g.nodes[a].labels, "Person") {
			continue
		}
		st, ok := rules.Init(elem(a))
		if !ok {
			continue
		}
		var walk func(cur id.UUID, st []any, used []id.UUID)
		walk = func(cur id.UUID, st []any, used []id.UUID) {
			if max >= 0 && len(used) >= max {
				return
			}
			for _, s := range g.step(cur, []string{"KNOWS"}, dir) {
				if slices.Contains(used, s[0]) {
					continue
				}
				ns, ok := rules.Step(st, elem(s[0]), elem(s[1]))
				if !ok {
					continue
				}
				nu := append(slices.Clone(used), s[0])
				emit(a, s[1], len(nu), ns)
				walk(s[1], ns, nu)
			}
		}
		walk(a, st, nil)
	}
}

// detourGraph is a chain S-A-M-T-U with a longer detour S-B-C-M: the shortest path to M (through A) costs more
// (id 3, a male node, the 2006 relationship) than the detour, and only the detour continues to T under a budget
// of 5 on id, at most one male node, or increasing creation dates. Rows are told apart by firstName.
func detourGraph() *memGraph {
	g := newMemGraph()
	d := func(y int) time.Time { return time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC) }
	n := map[string]id.UUID{}
	for _, x := range []struct {
		name, gender, last string
		cost               int
	}{{"S", "female", "X", 0}, {"A", "male", "Y", 3}, {"B", "female", "X", 1}, {"C", "female", "Z", 1},
		{"M", "female", "Y", 1}, {"T", "male", "Z", 2}, {"U", "female", "W", 0}} {
		n[x.name] = g.node("d"+x.name, "Person", map[string]any{"firstName": x.name, "id": x.cost, "gender": x.gender, "lastName": x.last})
	}
	for i, r := range []struct {
		a, b string
		year int
	}{{"S", "A", 2001}, {"A", "M", 2006}, {"S", "B", 2001}, {"B", "C", 2002}, {"C", "M", 2003}, {"M", "T", 2004}, {"T", "U", 2005}} {
		g.rel(fmt.Sprintf("dk%d", i), "KNOWS", n[r.a], n[r.b], map[string]any{"creationDate": d(r.year)})
	}
	return g
}

// ruleGraphs are the graphs of the rule tests with the property that identifies rows.
var ruleGraphs = []struct {
	name string
	g    func() *memGraph
	key  string
}{{"social", socialGraph, "id"}, {"detour", detourGraph, "firstName"}}

// refRows computes the expected rows of the rule queries below (ends / distance / paths) from refTrails; key is
// the property that identifies rows.
func refRows(t *testing.T, g *memGraph, cfg physical.RoundsConfig, dir ir.Direction, max int, key string) []string {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	rules, err := rounds.NewSet(cfg.Rules)
	if err != nil {
		t.Fatal(err)
	}
	type pair struct{ a, c id.UUID }
	dist := map[pair]int{}
	var paths []map[string]any
	refTrails(g, dir, max, rules, func(a, c id.UUID, hops int, st []any) {
		if !rules.Accept(st) {
			return
		}
		ai, ci := g.nodes[a].props[key], g.nodes[c].props[key]
		if cfg.Output == "paths" {
			paths = append(paths, map[string]any{"a." + key: ai, "c." + key: ci, "len": int64(hops)})
			return
		}
		if a == c {
			return
		}
		if d, ok := dist[pair{a, c}]; !ok || hops < d {
			dist[pair{a, c}] = hops
		}
	})
	rows := paths
	for p, d := range dist {
		r := map[string]any{"a." + key: g.nodes[p.a].props[key], "c." + key: g.nodes[p.c].props[key]}
		if cfg.Output == "distance" {
			r["d"] = int64(d)
		}
		rows = append(rows, r)
	}
	return canon(rows)
}

// ruleCases are rule configurations with a result that does not depend on merging (rules that still hold when a
// cycle is cut out of a walk, and whole-path rules, which do not merge).
var ruleCases = []struct {
	name string
	cfg  physical.RoundsConfig
}{
	{"monotone_rels_strict", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "monotone", Part: "rels", Prop: "creationDate", Strict: true}}}},
	{"monotone_rels", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "monotone", Part: "rels", Prop: "creationDate"}}}},
	{"monotone_nodes_desc", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "monotone", Prop: "id", Order: "desc"}}}},
	{"budget_nodes", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "budget", Prop: "id", Max: 9}}}},
	{"budget_nodes_5", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "budget", Prop: "id", Max: 5}}}},
	{"count_male", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "count", Prop: "gender", Op: "=", Value: "male", Max: 1}}}},
	{"same_as_start", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "same_as_start", Prop: "gender"}}}},
	{"differ_from_prev_nodes", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "differ_from_prev", Prop: "gender"}}}},
	{"budget_and_monotone", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "budget", Prop: "id", Max: 12},
		{Kind: "monotone", Part: "rels", Prop: "creationDate"}}}},
	{"simple", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "simple"}}}},
	{"distinct_values", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "distinct_values", Prop: "lastName"}}}},
	{"path_agg_sum", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "path_agg", Prop: "id", Agg: "sum", Op: "<=", Value: 9}}}},
	{"path_agg_distinct", physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "path_agg", Prop: "gender", Agg: "distinct", Op: "=", Value: 2}}}},
	{"sequence_paths", physical.RoundsConfig{Output: "paths", Rules: []physical.RuleSpec{{Kind: "sequence", Prop: "gender", Pattern: []any{"female", "male"}}}}},
}

// Rules (B, C) give the result of checking them on every trail, for every output, round size and placement.
func TestRoundsRules(t *testing.T) {
	prev := vectorSize
	vectorSize = 2
	defer func() { vectorSize = prev }()
	queries := map[string]string{
		"ends":     "MATCH p=(a:Person)-[:KNOWS*1..4]-(c:Person) WHERE a <> c WITH DISTINCT a, c RETURN a.%[1]s, c.%[1]s",
		"distance": "MATCH p=(a:Person)-[:KNOWS*]-(c:Person) WHERE a <> c WITH a, c, length(p) AS len WITH a, c, min(len) AS d RETURN a.%[1]s, c.%[1]s, d",
		"paths":    "MATCH p=(a:Person)-[:KNOWS*1..4]-(c:Person) RETURN a.%[1]s, c.%[1]s, length(p) AS len",
	}
	maxHops := map[string]int{"ends": 4, "distance": -1, "paths": 4}
	for _, rg := range ruleGraphs {
		g := rg.g()
		for _, rc := range ruleCases {
			outputs := []string{"ends", "distance", "paths"}
			if rc.cfg.Output != "" {
				outputs = []string{rc.cfg.Output}
			}
			for _, out := range outputs {
				cfg := rc.cfg
				cfg.Output = out
				want := refRows(t, g, cfg, ir.Both, maxHops[out], rg.key)
				q := fmt.Sprintf(queries[out], rg.key)
				for _, k := range []int{1, 2, 3} {
					for _, pname := range []string{"graph", "mixed", "all-kvs"} {
						cfg.K = k
						got := runRounds(t, g, pname, q, cfg)
						if strings.Join(got, "\n") != strings.Join(want, "\n") {
							t.Errorf("%s %s %s k=%d %s\n got: %v\nwant: %v", rg.name, rc.name, out, k, pname, got, want)
						}
					}
				}
			}
		}
	}
}

// A two-sided search gives the one-sided result (and the trails' shortest lengths) with mergeable rules.
func TestRoundsBidirectional(t *testing.T) {
	queries := map[string]string{
		"ends":     "MATCH (a:Person), (c:Person) WHERE a <> c MATCH p=(a)-[:KNOWS*]-(c) WITH DISTINCT a, c RETURN a.%[1]s, c.%[1]s",
		"distance": "MATCH (a:Person), (c:Person) WHERE a <> c MATCH p=(a)-[:KNOWS*]-(c) WITH a, c, length(p) AS len WITH a, c, min(len) AS d RETURN a.%[1]s, c.%[1]s, d",
	}
	for _, rg := range ruleGraphs {
		g := rg.g()
		for _, rc := range ruleCases {
			if !rc.cfg.Mergeable() {
				continue
			}
			for _, out := range []string{"ends", "distance"} {
				cfg := rc.cfg
				cfg.Output = out
				want := refRows(t, g, cfg, ir.Both, -1, rg.key)
				q := fmt.Sprintf(queries[out], rg.key)
				for _, k := range []int{1, 2} {
					for _, bi := range []bool{false, true} {
						cfg.K, cfg.Bidirectional = k, bi
						got := runRounds(t, g, "mixed", q, cfg)
						if strings.Join(got, "\n") != strings.Join(want, "\n") {
							t.Errorf("%s %s %s k=%d bidirectional=%v\n got: %v\nwant: %v", rg.name, rc.name, out, k, bi, got, want)
						}
					}
				}
			}
		}
	}
}

// Frontier operations: limit and stop_on return a subset, top_n a subset, adaptive_k the same result.
func TestRoundsFrontier(t *testing.T) {
	g := socialGraph()
	q := "MATCH p=(a:Person)-[:KNOWS*]-(c:Person) WHERE a <> c WITH DISTINCT a, c RETURN a.id, c.id"
	exact := runRounds(t, g, "mixed", q, physical.RoundsConfig{K: 1})
	subset := func(name string, got []string) {
		for _, r := range got {
			if !slices.Contains(exact, r) {
				t.Errorf("%s: %s is not in the exact result", name, r)
			}
		}
		if len(got) == 0 || len(got) > len(exact) {
			t.Errorf("%s: %d rows of %d", name, len(got), len(exact))
		}
	}
	got := runRounds(t, g, "mixed", q, physical.RoundsConfig{K: 1, Frontier: []physical.FrontierSpec{{Kind: "limit", N: 2}}})
	perRow := map[string]int{}
	for _, r := range got {
		perRow[strings.SplitN(r, ";", 2)[0]]++
	}
	for a, n := range perRow {
		if n > 2 {
			t.Errorf("limit 2: %s has %d ends", a, n)
		}
	}
	subset("limit", got)
	if len(got) >= len(exact) {
		t.Errorf("limit 2 returned every end")
	}
	subset("stop_on", runRounds(t, g, "mixed", q, physical.RoundsConfig{K: 1, Frontier: []physical.FrontierSpec{{Kind: "stop_on", Prop: "gender", Op: "=", Value: "female"}}}))
	subset("top_n", runRounds(t, g, "mixed", q, physical.RoundsConfig{K: 1, Frontier: []physical.FrontierSpec{{Kind: "top_n", N: 1, Prop: "id"}}}))
	for _, th := range []int{1, 3, 10} {
		got := runRounds(t, g, "mixed", q, physical.RoundsConfig{Frontier: []physical.FrontierSpec{{Kind: "adaptive_k", MinK: 1, MaxK: 3, Threshold: th}}})
		if strings.Join(got, "\n") != strings.Join(exact, "\n") {
			t.Errorf("adaptive_k threshold %d differs\n got: %v\nwant: %v", th, got, exact)
		}
	}
}

// Rounds are recorded per call: from p1 with k = 2 the first round reaches every node within 2 hops (p2..p6) and
// the frontier holds the new nodes at exactly 2 hops (p4, p6); no node is new after that.
func TestRoundsMetrics(t *testing.T) {
	g := socialGraph()
	q := "MATCH p=(a:Person {id: $x})-[:KNOWS*]-(c:Person) WHERE a <> c AND all(n IN nodes(p) WHERE n.gender <> 'x') WITH DISTINCT c RETURN c.id"
	md := placementsFor(t)["all-document"]
	p, cat, err := Plan(q, map[string]string{"x": "1"}, md, roundsPlan(physical.PathRounds, &physical.RoundsConfig{K: 2}))
	if err != nil {
		t.Fatal(err)
	}
	ex := New(context.Background(), &memBackend{g: g}, cat.TypeOf, tExec(ModelBulk))
	if _, err := ex.Execute(p); err != nil {
		t.Fatal(err)
	}
	var rs []string
	for _, st := range ex.Steps() {
		if st.Op != "RoundExpand" {
			continue
		}
		if st.Store != "neo4j" {
			t.Errorf("store %q, want neo4j", st.Store)
		}
		for _, r := range st.Rounds {
			rs = append(rs, fmt.Sprintf("%d/%d %s k=%d frontier=%d nodes=%d kept=%d ends=%d fetched=%v",
				r.Call, r.Round, r.Side, r.K, r.Frontier, r.Nodes, r.Kept, r.Ends, r.Fetched["mongo"] > 0))
		}
	}
	want := []string{
		"1/1 forward k=2 frontier=1 nodes=1 kept=2 ends=5 fetched=true",
		"1/2 forward k=2 frontier=2 nodes=2 kept=0 ends=0 fetched=false",
	}
	if strings.Join(rs, "\n") != strings.Join(want, "\n") {
		t.Errorf("rounds\n got: %v\nwant: %v\n%s", rs, want, physical.Dump(p))
	}
}

// chainGraph is P1-P2-…-P7 (ids 1..7) with creation dates increasing along it; P5 is an Ono.
func chainGraph() *memGraph {
	g := newMemGraph()
	var ps []id.UUID
	for i := 1; i <= 7; i++ {
		last := "Lee"
		if i == 5 {
			last = "Ono"
		}
		gender := [2]string{"female", "male"}[i%2]
		ps = append(ps, g.node(fmt.Sprintf("q%d", i), "Person", map[string]any{"id": i, "lastName": last, "gender": gender}))
	}
	for i := 1; i < len(ps); i++ {
		g.rel(fmt.Sprintf("qk%d", i), "KNOWS", ps[i-1], ps[i], map[string]any{"creationDate": time.Date(2000+i, 1, 1, 0, 0, 0, 0, time.UTC)})
	}
	return g
}

// treeGraph is a binary tree of 15 people (ids 1..15, i knows 2i and 2i+1); P6 is an Ono.
func treeGraph() *memGraph {
	g := newMemGraph()
	ps := map[int]id.UUID{}
	for i := 1; i <= 15; i++ {
		last := "Lee"
		if i == 6 {
			last = "Ono"
		}
		ps[i] = g.node(fmt.Sprintf("t%d", i), "Person", map[string]any{"id": i, "lastName": last, "gender": [2]string{"female", "male"}[i%2]})
	}
	for i := 2; i <= 15; i++ {
		g.rel(fmt.Sprintf("tk%d", i), "KNOWS", ps[i/2], ps[i], map[string]any{"creationDate": time.Date(2000+i, 1, 1, 0, 0, 0, 0, time.UTC)})
	}
	return g
}

// trailCount is how many paths one expansion of 1..max hops (max < 0: any) from start returns: the trails whose
// nodes after the start all pass ok (Neo4j checks such a condition during the expansion).
func trailCount(g *memGraph, start id.UUID, max int, ok func(id.UUID) bool) int {
	n := 0
	var walk func(cur id.UUID, used []id.UUID)
	walk = func(cur id.UUID, used []id.UUID) {
		if max >= 0 && len(used) >= max {
			return
		}
		for _, s := range g.step(cur, []string{"KNOWS"}, ir.Both) {
			if slices.Contains(used, s[0]) || !ok(s[1]) {
				continue
			}
			n++
			walk(s[1], append(slices.Clone(used), s[0]))
		}
	}
	walk(start, nil)
	return n
}

// All rounds together return no more paths than one expansion of the whole range: a round returns no path whose
// end fails a condition that holds on the path's end, and does not walk back the way a partial path came. Without
// rules this holds on any graph; with rules, or partial paths kept apart, a round keeps out only what every
// partial path shares, which is the whole way back on a chain (on a branching graph a round may still walk back
// to a partial path's own predecessor).
func TestRoundsBound(t *testing.T) {
	type graph struct {
		name string
		g    *memGraph
	}
	social, chain, tree := graph{"social", socialGraph()}, graph{"chain", chainGraph()}, graph{"tree", treeGraph()}
	const ends = "MATCH p=(a:Person {id: $x})-[:KNOWS*1..4]-(c:Person) WHERE a <> c AND all(n IN nodes(p) WHERE n.lastName <> 'Ono') WITH DISTINCT c RETURN c.id"
	cases := []struct {
		name, q string
		max     int
		cond    bool // the query has the lastName condition
		cfg     physical.RoundsConfig
		graphs  []graph
	}{
		{"ends", ends, 4, true, physical.RoundsConfig{}, []graph{social, chain, tree}},
		{"distance", "MATCH p=(a:Person {id: $x})-[:KNOWS*]-(c:Person) WHERE a <> c AND all(n IN nodes(p) WHERE n.lastName <> 'Ono') WITH c, length(p) AS len WITH c, min(len) AS d RETURN c.id, d",
			-1, true, physical.RoundsConfig{Output: "distance"}, []graph{social, chain, tree}},
		{"rule", "MATCH p=(a:Person {id: $x})-[:KNOWS*1..6]-(c:Person) WHERE a <> c WITH DISTINCT c RETURN c.id", 6, false,
			physical.RoundsConfig{Rules: []physical.RuleSpec{{Kind: "monotone", Part: "rels", Prop: "creationDate", Strict: true}}}, []graph{chain}},
		{"paths", "MATCH p=(a:Person {id: $x})-[:KNOWS*1..6]-(c:Person) RETURN c.id, length(p) AS len", 6, false,
			physical.RoundsConfig{Output: "paths"}, []graph{chain}},
	}
	for _, c := range cases {
		for _, gr := range c.graphs {
			var start id.UUID
			for _, u := range gr.g.order {
				if gr.g.nodes[u].props["id"] == int64(1) {
					start = u
				}
			}
			want := postRows(t, gr.g, c.q)
			for _, pname := range []string{"graph", "all-kvs"} {
				ok := func(u id.UUID) bool { return !c.cond || pname != "graph" || gr.g.nodes[u].props["lastName"] != "Ono" }
				limit := trailCount(gr.g, start, c.max, ok)
				for _, k := range []int{1, 2, 3} {
					cfg := c.cfg
					cfg.K = k
					p, cat, err := Plan(c.q, map[string]string{"x": "1"}, placementsFor(t)[pname], roundsPlan(physical.PathRounds, &cfg))
					if err != nil {
						t.Fatal(err)
					}
					ex := New(context.Background(), &memBackend{g: gr.g}, cat.TypeOf, tExec(ModelBulk))
					rows, err := ex.Execute(p)
					if err != nil {
						t.Fatal(err)
					}
					if got := canon(OutputRows(p, rows)); strings.Join(got, "\n") != strings.Join(want, "\n") {
						t.Errorf("%s %s %s k=%d\n got: %v\nwant: %v", c.name, gr.name, pname, k, got, want)
					}
					paths := 0
					for _, st := range ex.Steps() {
						for _, r := range st.Rounds {
							paths += r.Paths
						}
					}
					if paths > limit {
						t.Errorf("%s %s %s k=%d: the rounds returned %d paths, one expansion %d\n%s", c.name, gr.name, pname, k, paths, limit, physical.Dump(p))
					}
				}
			}
		}
	}
}

// Shapes RoundExpand cannot run fall back to another strategy without a configuration and fail with one.
func TestRoundsPlanning(t *testing.T) {
	md := placementsFor(t)["mixed"]
	// shape: the query itself cannot run in rounds (not only the given configuration).
	cases := []struct {
		q, err string
		cfg    physical.RoundsConfig
		shape  bool
	}{
		{"MATCH p=(a:Person {id: $x})-[:KNOWS*1..3]-(c:Person) RETURN c.id", "needs DISTINCT", physical.RoundsConfig{}, true},
		{"MATCH p=(a:Person {id: $x})-[:KNOWS*1..3]-(c:Person) WITH DISTINCT c RETURN c.id", "WHERE a <> c", physical.RoundsConfig{}, true},
		{"MATCH p=(a:Person {id: $x})-[:KNOWS*2..3]-(c:Person) WHERE a <> c WITH DISTINCT c RETURN c.id", "minimum of 1", physical.RoundsConfig{}, true},
		{"MATCH p=(a:Person {id: $x})-[:KNOWS*1..3]-(c:Person) WHERE a <> c WITH DISTINCT c, length(p) AS len RETURN c.id, len", "uses the path", physical.RoundsConfig{}, true},
		{"MATCH p=(a:Person {id: $x})-[:KNOWS*1..3]-(c:Person) WHERE a <> c WITH DISTINCT c, length(p) AS len RETURN c.id, len", "min aggregates", physical.RoundsConfig{Output: "distance"}, false},
		{"MATCH p=(a:Person {id: $x})-[:KNOWS*1..3]-(c:Person) WHERE a <> c WITH DISTINCT c RETURN c.id", "both ends bound", physical.RoundsConfig{Bidirectional: true}, false},
		{"MATCH p=(a:Person {id: $x})-[*1..3]-(c:Person) WHERE a <> c WITH DISTINCT c RETURN c.id", "relationship types", physical.RoundsConfig{}, true},
	}
	for _, c := range cases {
		cfg := c.cfg
		_, _, err := Plan(c.q, map[string]string{"x": "1"}, md, roundsPlan(physical.PathRounds, &cfg))
		if err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: error %v, want %q", c.q, err, c.err)
		}
		if !c.shape {
			continue
		}
		p, _, err := Plan(c.q, map[string]string{"x": "1"}, md, roundsPlan(physical.PathRounds, nil))
		if err != nil {
			t.Errorf("%s without a configuration: %v", c.q, err)
		} else if strings.Contains(physical.Dump(p), "RoundExpand") {
			t.Errorf("%s without a configuration: RoundExpand", c.q)
		}
	}
}
