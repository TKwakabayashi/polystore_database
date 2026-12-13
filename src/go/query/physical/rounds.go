package physical

// rounds.go: variable-length expansions run in rounds of up to K hops by the coordinator (PathRounds,
// RoundExpand). Each round sends one Neo4j query from the frontier, reads the values the conditions and rules
// need from their stores, applies the segment conditions (A) and the rules (B: small state per partial path,
// C: whole-path state), merges partial paths with the same node and state, and applies the frontier
// operations (D) before the next round. Two-sided search expands from both bound ends and stops where they meet.

import (
	"fmt"
	"slices"
	"strings"

	"polystore_database/src/go/base/kind"
	"polystore_database/src/go/query/ir"
)

// RoundsConfig selects what a RoundExpand does at round boundaries. A workload carries a default; a spec tuning
// may replace it.
type RoundsConfig struct {
	// K is the number of hops per round (default 1).
	K int `json:"k"`
	// Rules are the path rules (B and C). Segment conditions in the query (all / none over nodes(p) or
	// relationships(p)) apply as well (A).
	Rules []RuleSpec `json:"rules"`
	// Frontier are the operations on the frontier after each round (D).
	Frontier []FrontierSpec `json:"frontier"`
	// Output is "ends" (distinct ends, the default), "distance" (one shortest witness path per end) or "paths"
	// (every path, as Cypher enumerates them).
	Output string `json:"output"`
	// Bidirectional expands from both ends when both are bound (MATCH (a {…}), (b {…}) MATCH p = (a)-[*]-(b)).
	Bidirectional bool `json:"bidirectional"`
}

// RuleSpec is one path rule.
//
//	monotone          Prop of Part increases (Order asc) or decreases (desc) along the path; Strict forbids equal values
//	budget            the sum of Prop over Part stays <= Max (values must not be negative)
//	count             at most Max elements of Part have Prop Op Value
//	same_as_start     every node has the start's Prop (Part nodes)
//	differ_from_prev  consecutive elements of Part have different Prop
//	sequence          the Prop values of Part follow Pattern, repeated (walk semantics)
//	simple            no node is repeated (C)
//	distinct_values   the Prop values of Part are all different (C)
//	path_agg          Agg (sum / avg / min / max / distinct) of Prop over Part Op Value at the end of the path (C)
type RuleSpec struct {
	Kind    string  `json:"kind"`
	Part    string  `json:"part"` // nodes (default) or rels
	Prop    string  `json:"prop"`
	Order   string  `json:"order"`
	Strict  bool    `json:"strict"`
	Max     float64 `json:"max"`
	Op      string  `json:"op"`
	Value   any     `json:"value"`
	Agg     string  `json:"agg"`
	Pattern []any   `json:"pattern"`
}

// FrontierSpec is one operation on the frontier after a round.
//
//	top_n       keep the N frontier nodes with the highest (Order desc) or lowest (asc) Prop, per input row (approximate)
//	stop_on     stop an input row once a node with Prop Op Value is reached (subset)
//	limit       stop an input row after N ends (subset)
//	adaptive_k  next round's K is MaxK while the frontier has at most Threshold nodes, else MinK
type FrontierSpec struct {
	Kind      string `json:"kind"`
	N         int    `json:"n"`
	Prop      string `json:"prop"`
	Order     string `json:"order"`
	Op        string `json:"op"`
	Value     any    `json:"value"`
	MinK      int    `json:"min_k"`
	MaxK      int    `json:"max_k"`
	Threshold int    `json:"threshold"`
}

// Semantics says how a configuration's results relate to the Cypher meaning (relationships not repeated).
type Semantics int

const (
	SemExact  Semantics = iota // the same results
	SemWalk                    // a walk may repeat relationships: results may differ
	SemSubset                  // a subset of the results
	SemApprox                  // approximate
)

var semanticsNames = [...]string{"exact", "walk", "subset", "approx"}

func (s Semantics) String() string { return semanticsNames[s] }

var ruleKinds = map[string]bool{"monotone": true, "budget": true, "count": true, "same_as_start": true,
	"differ_from_prev": true, "sequence": true, "simple": true, "distinct_values": true, "path_agg": true}

// wholePath rules keep state that cannot be merged (C).
var wholePath = map[string]bool{"simple": true, "distinct_values": true, "path_agg": true}

var compareOps = map[string]bool{"=": true, "<>": true, "<": true, "<=": true, ">": true, ">=": true}

// Validate checks the configuration and fills defaults.
func (c *RoundsConfig) Validate() error {
	if c.K == 0 {
		c.K = 1
	}
	if c.K < 1 {
		return fmt.Errorf("rounds: k must be >= 1")
	}
	switch c.Output {
	case "":
		c.Output = "ends"
	case "ends", "distance", "paths":
	default:
		return fmt.Errorf("rounds: output must be ends, distance or paths, not %q", c.Output)
	}
	for i := range c.Rules {
		r := &c.Rules[i]
		if !ruleKinds[r.Kind] {
			return fmt.Errorf("rounds: unknown rule %q", r.Kind)
		}
		switch r.Part {
		case "":
			r.Part = "nodes"
		case "nodes", "rels":
		default:
			return fmt.Errorf("rounds: rule %s: part must be nodes or rels", r.Kind)
		}
		if r.Kind != "simple" && r.Prop == "" {
			return fmt.Errorf("rounds: rule %s needs prop", r.Kind)
		}
		switch r.Kind {
		case "monotone":
			if r.Order == "" {
				r.Order = "asc"
			}
			if r.Order != "asc" && r.Order != "desc" {
				return fmt.Errorf("rounds: monotone order must be asc or desc")
			}
		case "count", "path_agg":
			if !compareOps[r.Op] {
				return fmt.Errorf("rounds: rule %s: op must be one of = <> < <= > >=", r.Kind)
			}
			if r.Kind == "path_agg" && !slices.Contains([]string{"sum", "avg", "min", "max", "distinct"}, r.Agg) {
				return fmt.Errorf("rounds: path_agg agg must be sum, avg, min, max or distinct")
			}
		case "same_as_start":
			if r.Part != "nodes" {
				return fmt.Errorf("rounds: same_as_start applies to nodes")
			}
		case "sequence":
			if len(r.Pattern) == 0 {
				return fmt.Errorf("rounds: sequence needs a pattern")
			}
		}
	}
	for i := range c.Frontier {
		f := &c.Frontier[i]
		switch f.Kind {
		case "top_n", "limit":
			if f.N < 1 {
				return fmt.Errorf("rounds: %s needs n >= 1", f.Kind)
			}
			if f.Kind == "top_n" {
				if f.Prop == "" {
					return fmt.Errorf("rounds: top_n needs prop")
				}
				if f.Order == "" {
					f.Order = "desc"
				}
			}
		case "stop_on":
			if f.Prop == "" || !compareOps[f.Op] {
				return fmt.Errorf("rounds: stop_on needs prop and op")
			}
		case "adaptive_k":
			if f.MinK < 1 || f.MaxK < f.MinK || f.Threshold < 1 {
				return fmt.Errorf("rounds: adaptive_k needs 1 <= min_k <= max_k and threshold >= 1")
			}
		default:
			return fmt.Errorf("rounds: unknown frontier operation %q", f.Kind)
		}
	}
	if c.Output == "paths" && c.Bidirectional {
		return fmt.Errorf("rounds: bidirectional search returns ends or distance, not paths")
	}
	if c.Bidirectional {
		for _, r := range c.Rules {
			if wholePath[r.Kind] || r.Kind == "sequence" {
				return fmt.Errorf("rounds: rule %s cannot run bidirectionally", r.Kind)
			}
		}
		for _, f := range c.Frontier {
			if f.Kind != "adaptive_k" {
				return fmt.Errorf("rounds: frontier operation %s cannot run bidirectionally", f.Kind)
			}
		}
	}
	return nil
}

// Mergeable reports whether partial paths with the same node and rule state merge (every rule keeps a small state
// and the output is not every path).
func (c *RoundsConfig) Mergeable() bool {
	if c.Output == "paths" {
		return false
	}
	for _, r := range c.Rules {
		if wholePath[r.Kind] {
			return false
		}
	}
	return true
}

// Semantics is the weakest relation of the configuration's results to the Cypher meaning. Merged partial paths
// are walks; a rule that still holds when a cycle is cut out of a walk gives the same ends and distances as
// Cypher's paths without repeated relationships, the others (sequence, differ_from_prev on relationships) may not.
func (c *RoundsConfig) Semantics() Semantics {
	s := SemExact
	worse := func(t Semantics) {
		if t > s {
			s = t
		}
	}
	if c.Mergeable() && !c.cycleSafe() {
		worse(SemWalk)
	}
	for _, f := range c.Frontier {
		switch f.Kind {
		case "stop_on", "limit":
			worse(SemSubset)
		case "top_n":
			worse(SemApprox)
		}
	}
	return s
}

// cycleSafe reports whether every rule still holds, with a state at least as good, when a cycle is cut out of a
// walk (all but sequence and differ_from_prev on relationships).
func (c *RoundsConfig) cycleSafe() bool {
	for _, r := range c.Rules {
		if r.Kind == "sequence" || (r.Kind == "differ_from_prev" && r.Part == "rels") {
			return false
		}
	}
	return true
}

// props returns the element properties the rules and frontier operations read, per part.
func (c *RoundsConfig) props() (nodes, rels []string) {
	add := func(xs []string, p string) []string {
		if p != "" && !slices.Contains(xs, p) {
			xs = append(xs, p)
		}
		return xs
	}
	for _, r := range c.Rules {
		if r.Part == "rels" {
			rels = add(rels, r.Prop)
		} else {
			nodes = add(nodes, r.Prop)
		}
	}
	for _, f := range c.Frontier {
		nodes = add(nodes, f.Prop)
	}
	return nodes, rels
}

// RoundExpand is a variable-length expansion run in rounds by the coordinator (PathRounds; see rounds.go).
// Rows bind To and, when EmitSeg, the segment column (a witness path with output distance, each path with
// output paths). With Into, To is bound in the input (IntoCol) and the expansion only connects the two ends.
type RoundExpand struct {
	Input  Node
	Op     *ir.VarLengthExpand
	Config RoundsConfig
	// Chunk expands the frontier by 1..K hops: Boundary(StepFrom) -> VarLengthExpand(StepFrom … StepTo) with the
	// segment conditions on Neo4j values inside (over the round's inner nodes and its relationships). It returns
	// StepFrom, the round segment (inner nodes and relationships) and StepTo.
	Chunk *StoreQuery
	// NodePreds are every node segment condition (on columns RoundNode+"."+prop); NodeOff marks the ones on values
	// outside Neo4j (Neo4j checks the others inside the round). RelPreds are the relationship conditions on values
	// outside Neo4j (RoundRel+"."+prop).
	NodePreds []ir.Expr
	NodeOff   []bool
	RelPreds  []ir.Expr
	// Fetches read element values by id (Source RoundNode or RoundRel), the Neo4j ones included.
	Fetches []*ListFetch
	// IntoCol is the bound end when the expansion connects two bound nodes (Filter(To = IntoCol) above it).
	IntoCol string
	// ExcludesStart is set when a filter above drops rows whose end is the start (From <> To).
	ExcludesStart bool
	EmitSeg       bool
	// Exclude is what the round query keeps out of its paths: the id set RoundSeen, bound per round.
	Exclude Exclusion
}

// Exclusion is what a round query keeps out of its paths. A round from a merged frontier node can walk back the
// way a partial path came, which one expansion of the whole range never does (relationships are not repeated);
// keeping those paths out bounds every round's paths by that expansion's.
type Exclusion int

const (
	ExcludeNone        Exclusion = iota
	ExcludeVisited               // nodes every row has reached (merging without rules: a node is reached once)
	ExcludePrefixNodes           // nodes on every frontier partial path (rules a cut cycle does not break)
	ExcludePrefixRels            // relationships on every frontier partial path (partial paths kept apart)
)

func (x Exclusion) String() string {
	return [...]string{"none", "visited nodes", "prefix nodes", "prefix relationships"}[x]
}

// Columns of a RoundExpand round, and the id set its query excludes (the element variable RoundElem).
const (
	RoundSeg  = "_rseg"
	RoundNode = "_rn"
	RoundRel  = "_rr"
	RoundSeen = "_rseen"
	RoundElem = "_rv"
)

func (r *RoundExpand) Children() []Node { return []Node{r.Input} }
func (r *RoundExpand) Describe() string {
	d := "RoundExpand" + strings.TrimPrefix(r.Op.Describe(), "VarLengthExpand")
	d = strings.Replace(d, " emit "+ir.SegColumn(r.Op.Seg), "", 1)
	d += fmt.Sprintf(" k=%d output=%s", r.Config.K, r.Config.Output)
	if r.IntoCol != "" {
		d += " into " + r.IntoCol
		if r.Config.Bidirectional {
			d += " bidirectional"
		}
	}
	if r.EmitSeg {
		d += " emit " + ir.SegColumn(r.Op.Seg)
	}
	return d
}

// describeRules prints the rules and frontier operations for Dump.
func (r *RoundExpand) describeRules() []string {
	var out []string
	for _, x := range r.Config.Rules {
		s := x.Kind + "(" + x.Part
		if x.Prop != "" {
			s += "." + x.Prop
		}
		switch x.Kind {
		case "monotone":
			s += " " + x.Order
			if x.Strict {
				s += " strict"
			}
		case "budget":
			s += fmt.Sprintf(" <= %v", x.Max)
		case "count":
			s += fmt.Sprintf(" %s %v at most %v", x.Op, x.Value, x.Max)
		case "path_agg":
			s += fmt.Sprintf(" %s %s %v", x.Agg, x.Op, x.Value)
		case "sequence":
			s += fmt.Sprintf(" %v", x.Pattern)
		}
		out = append(out, "rule "+s+")")
	}
	for _, f := range r.Config.Frontier {
		s := "frontier " + f.Kind
		switch f.Kind {
		case "top_n":
			s += fmt.Sprintf(" %d by %s %s", f.N, f.Prop, f.Order)
		case "limit":
			s += fmt.Sprintf(" %d", f.N)
		case "stop_on":
			s += fmt.Sprintf(" %s %s %v", f.Prop, f.Op, f.Value)
		case "adaptive_k":
			s += fmt.Sprintf(" %d..%d at %d", f.MinK, f.MaxK, f.Threshold)
		}
		out = append(out, s)
	}
	return out
}

// roundInfo is what a RoundExpand needs to know about the operators above its expansion.
type roundInfo struct {
	multFree      bool   // the result does not depend on how many paths reach a row (DISTINCT, min / max above)
	minOnly       bool   // multFree by an aggregation of min only (a shortest path per end gives the same result)
	segUsed       bool   // an operator above reads the path
	intoCol       string // the bound end: Filter(To = col) right above
	excludesStart bool   // Filter(From <> To) above
}

// roundInfoOf looks at the operators above x.
func (pl *planner) roundInfoOf(x *ir.VarLengthExpand) roundInfo {
	var info roundInfo
	inInput := map[string]bool{}
	for _, c := range ir.TopCols(x.Input) {
		inInput[c] = true
	}
	isCol := func(e ir.Expr, k string) bool {
		c, ok := e.(*ir.Column)
		return ok && c.Key == k
	}
	pair := func(b *ir.Bin, a, c string) bool {
		return (isCol(b.L, a) && isCol(b.R, c)) || (isCol(b.L, c) && isCol(b.R, a))
	}
	for n := pl.parent[x]; n != nil; n = pl.parent[n] {
		if contains(ir.Refs(n), ir.SegColumn(x.Seg)) {
			info.segUsed = true
		}
	}
	n := pl.parent[x]
	direct := true
	for n != nil {
		switch y := n.(type) {
		case *ir.Filter:
			for _, t := range conjuncts(y.Pred) {
				if b, ok := t.(*ir.Bin); ok {
					if b.Op == "=" && direct && info.intoCol == "" {
						for _, k := range []string{colKey(b.L), colKey(b.R)} {
							if k != "" && k != x.To && inInput[k] && pair(b, x.To, k) {
								info.intoCol = k
							}
						}
					}
					if b.Op == "<>" && pair(b, x.From, x.To) {
						info.excludesStart = true
					}
				}
				if u, ok := t.(*ir.Un); ok && u.Op == "NOT" {
					if b, ok := u.X.(*ir.Bin); ok && b.Op == "=" && pair(b, x.From, x.To) {
						info.excludesStart = true
					}
				}
			}
		case *ir.Distinct:
			info.multFree = true
		case *ir.Aggregation:
			free, minOnly := true, true
			for _, a := range y.Aggs {
				if !a.Distinct && a.Fn != "min" && a.Fn != "max" {
					free = false
				}
				if a.Fn != "min" {
					minOnly = false
				}
			}
			info.multFree, info.minOnly = free, free && minOnly
			return info
		case *ir.Limit:
			return info
		default:
			direct = false
		}
		if info.multFree {
			// Keep looking for the start exclusion only through filters below the DISTINCT.
			return info
		}
		n = pl.parent[n]
	}
	return info
}

// endCovered returns whether a node segment condition also holds on the path's end: filters right above x check
// it on To, or, when the end is bound (into), filters right below x check it on that end, and on From too for a
// two-sided search (the backward rounds end at From).
func (pl *planner) endCovered(x *ir.VarLengthExpand, info roundInfo, bidirectional bool) func(ir.SegPred) bool {
	conds := map[string]bool{}
	ends := []string{x.To}
	n, next := pl.parent[x], func(n ir.Node) ir.Node { return pl.parent[n] }
	if info.intoCol != "" {
		ends = []string{info.intoCol}
		if bidirectional {
			ends = append(ends, x.From)
		}
		n, next = x.Input, ir.Child
	}
	for ; n != nil; n = next(n) {
		if f, ok := n.(*ir.Filter); ok {
			for _, t := range conjuncts(f.Pred) {
				conds[pl.typeExpr(t, nil).String()] = true // filters above are typed only when they are added
			}
		} else if _, ok := n.(*ir.GetProperty); !ok {
			break
		}
	}
	return func(sp ir.SegPred) bool {
		for _, e := range ends {
			if !conds[ir.Transform(sp.Pred, elemToColumn(sp.Var, e)).String()] {
				return false
			}
		}
		return true
	}
}

func colKey(e ir.Expr) string {
	if c, ok := e.(*ir.Column); ok {
		return c.Key
	}
	return ""
}

// roundExpand plans x as a RoundExpand (PathRounds), or reports why it cannot.
func (pl *planner) roundExpand(x *ir.VarLengthExpand) (*RoundExpand, error) {
	cfg := RoundsConfig{}
	if pl.opt.Rounds != nil {
		cfg = *pl.opt.Rounds
		cfg.Rules = slices.Clone(cfg.Rules)
		cfg.Frontier = slices.Clone(cfg.Frontier)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if len(x.Types) == 0 {
		return nil, fmt.Errorf("rounds: the expansion needs relationship types")
	}
	inner := pl.cat.ElemLabels(x.Types, ir.SegNodes)
	if len(inner) == 0 || !pl.cat.HaveLabels(x.Types, x.InnerLabels) {
		return nil, fmt.Errorf("rounds: the relationship types do not tell the inner nodes' labels")
	}
	for _, l := range inner {
		if len(x.ToLabels) > 0 && !contains(x.ToLabels, l) {
			return nil, fmt.Errorf("rounds: nodes the types reach are not all %v", x.ToLabels)
		}
	}
	info := pl.roundInfoOf(x)
	if cfg.Output != "paths" {
		if !info.multFree {
			return nil, fmt.Errorf("rounds: output %s needs DISTINCT (or min / max only) above the expansion; use output paths", cfg.Output)
		}
		if x.EmitPath || info.segUsed {
			if cfg.Output == "ends" {
				return nil, fmt.Errorf("rounds: the query uses the path; use output distance or paths")
			}
			if !info.minOnly {
				return nil, fmt.Errorf("rounds: output distance keeps one shortest path per end, so the path may only feed min aggregates (min(length(p))); use output paths")
			}
		}
	}
	if cfg.Mergeable() {
		if x.Range.Min != 1 {
			return nil, fmt.Errorf("rounds: merging partial paths needs a minimum of 1 hop")
		}
		if info.intoCol == "" && !info.excludesStart && overlap(pl.nodeLabels[x.From], inner) {
			return nil, fmt.Errorf("rounds: add WHERE %s <> %s (a path may return to its start)", x.From, x.To)
		}
	}
	if cfg.Bidirectional && info.intoCol == "" {
		return nil, fmt.Errorf("rounds: bidirectional search needs both ends bound")
	}
	re := &RoundExpand{Op: x, Config: cfg, IntoCol: info.intoCol, ExcludesStart: info.excludesStart}

	// Split the segment conditions: those on Neo4j values go inside the round's query too.
	var inGraph []ir.SegPred
	nodeLabels := append(slices.Clone(pl.nodeLabels[x.From]), inner...)
	nodeLabels = dedup(append(nodeLabels, x.ToLabels...))
	if info.intoCol != "" {
		nodeLabels = dedup(append(nodeLabels, pl.nodeLabels[info.intoCol]...))
	}
	need := map[string]map[string][]string{} // part -> prop -> labels
	addNeed := func(part, prop string, labels []string) {
		if need[part] == nil {
			need[part] = map[string][]string{}
		}
		need[part][prop] = dedup(append(need[part][prop], labels...))
	}
	// all(x: A AND B) is all(x: A) AND all(x: B): split so the conjuncts on Neo4j values prune inside the round.
	var segPreds []ir.SegPred
	for _, sp := range x.SegPreds {
		for _, c := range conjuncts(sp.Pred) {
			segPreds = append(segPreds, ir.SegPred{Part: sp.Part, Var: sp.Var, Pred: c})
		}
	}
	for _, sp := range segPreds {
		labels, obj := inner, ir.NodeObj
		if sp.Part == ir.SegRels {
			labels, obj = x.Types, ir.RelObj
		}
		off := false
		for _, prop := range elemProps(sp.Pred, sp.Var) {
			for _, l := range labels {
				if pl.cat.StoreOf("", obj, []string{l}, prop) != kind.Neo4j {
					off = true
				}
			}
		}
		if !off {
			inGraph = append(inGraph, sp)
		}
		if sp.Part == ir.SegRels {
			if off {
				re.RelPreds = append(re.RelPreds, ir.Transform(sp.Pred, elemToColumn(sp.Var, RoundRel)))
				for _, prop := range elemProps(sp.Pred, sp.Var) {
					addNeed("rels", prop, x.Types)
				}
			}
			continue
		}
		re.NodePreds = append(re.NodePreds, ir.Transform(sp.Pred, elemToColumn(sp.Var, RoundNode)))
		re.NodeOff = append(re.NodeOff, off)
		for _, prop := range elemProps(sp.Pred, sp.Var) {
			addNeed("nodes", prop, nodeLabels)
		}
	}
	nprops, rprops := cfg.props()
	for _, p := range nprops {
		addNeed("nodes", p, nodeLabels)
	}
	for _, p := range rprops {
		addNeed("rels", p, x.Types)
	}
	for _, part := range []string{"nodes", "rels"} {
		props := make([]string, 0, len(need[part]))
		for p := range need[part] {
			props = append(props, p)
		}
		slices.Sort(props)
		for _, prop := range props {
			obj, src, sp := ir.NodeObj, RoundNode, ir.SegNodes
			if part == "rels" {
				obj, src, sp = ir.RelObj, RoundRel, ir.SegRels
			}
			byStore := map[kind.Kind][]string{}
			var stores []kind.Kind
			for _, l := range need[part][prop] {
				k := pl.cat.StoreOf("", obj, []string{l}, prop)
				if _, ok := byStore[k]; !ok {
					stores = append(stores, k)
				}
				byStore[k] = append(byStore[k], l)
			}
			for _, k := range stores {
				re.Fetches = append(re.Fetches, &ListFetch{Store: k, Source: src, Part: sp, Prop: prop, Labels: byStore[k]})
			}
		}
	}

	// A node condition that also holds on the path's end holds on every node of a round after its start: Neo4j
	// checks it during the round's expansion and returns no path whose end fails it.
	covered := pl.endCovered(x, info, cfg.Bidirectional)
	for i, sp := range inGraph {
		if sp.Part == ir.SegNodes && covered(sp) {
			inGraph[i].End = true
		}
	}
	excl := &ir.Un{Op: "NOT", X: &ir.InSet{Var: RoundElem, Elem: true, Set: RoundSeen}}
	switch {
	case !cfg.Mergeable():
		re.Exclude = ExcludePrefixRels
		inGraph = append(inGraph, ir.SegPred{Part: ir.SegRels, Var: RoundElem, Pred: excl})
	case len(cfg.Rules) == 0:
		re.Exclude = ExcludeVisited
	case cfg.cycleSafe():
		re.Exclude = ExcludePrefixNodes
	}
	if re.Exclude == ExcludeVisited || re.Exclude == ExcludePrefixNodes {
		inGraph = append(inGraph, ir.SegPred{Part: ir.SegNodes, Var: RoundElem, Pred: excl, End: true})
	}

	frontier := dedup(append(slices.Clone(pl.nodeLabels[x.From]), inner...))
	if info.intoCol != "" {
		frontier = dedup(append(frontier, pl.nodeLabels[info.intoCol]...))
	}
	var ops ir.Node = &ir.Boundary{Cols: []string{StepFrom}, Labels: map[string][]string{StepFrom: frontier}}
	if len(pl.nodeLabels[x.From]) == 0 {
		ops = &ir.Boundary{Cols: []string{StepFrom}}
	}
	ops = &ir.VarLengthExpand{Input: ops, From: StepFrom, Seg: RoundSeg, To: StepTo, Types: x.Types, Dir: x.Dir,
		Range: ir.HopRange{Min: 1, Max: cfg.K}, SegPreds: inGraph, InnerLabels: x.InnerLabels}
	re.Chunk = &StoreQuery{StoreQuery: ir.StoreQuery{Store: kind.Neo4j, Ops: ops, Keys: []string{StepFrom},
		Outputs: []string{StepFrom, ir.SegColumn(RoundSeg), StepTo}}}
	return re, nil
}

// ChunkQuery returns the round query with K hops, reversed when back (the search from the bound end).
func (r *RoundExpand) ChunkQuery(k int, back bool) *StoreQuery {
	v := *r.Chunk.Ops.(*ir.VarLengthExpand)
	v.Range = ir.HopRange{Min: 1, Max: k}
	if back {
		v.Dir = v.Dir.Reverse()
	}
	q := *r.Chunk
	q.Ops = &v
	return &q
}

func overlap(a, b []string) bool {
	if len(a) == 0 {
		return true // unknown labels may overlap
	}
	for _, x := range a {
		if contains(b, x) {
			return true
		}
	}
	return false
}

func dedup(xs []string) []string {
	var out []string
	for _, x := range xs {
		if !contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}
