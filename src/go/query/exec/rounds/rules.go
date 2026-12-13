// Package rounds holds the path rules of a RoundExpand (physical.RuleSpec): the state each keeps along a partial
// path, how it advances by one hop, when two states merge and which is better, and how the two halves of a
// bidirectional search join.
package rounds

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"polystore_database/src/go/query/eval"
	"polystore_database/src/go/query/ir"
	"polystore_database/src/go/query/physical"
)

// Elem is a path element with the property values the rules read.
type Elem struct {
	ID   any
	Vals map[string]any
}

func (e Elem) val(p string) any {
	if e.Vals == nil {
		return nil
	}
	return e.Vals[p]
}

// Rule is one path rule. States are immutable values: Step returns a new state.
type Rule interface {
	// Init is the state after the start node (false: no path from this start satisfies the rule).
	Init(start Elem) (any, bool)
	// Step advances the state by one hop (the relationship and the node it reaches); false drops the path.
	Step(s any, rel, node Elem) (any, bool)
	// Accept reports whether a path ending in state s is a result (rules on the whole path decide at the end).
	Accept(s any) bool
	// Key is the part of the merge key the state adds ("" when every state of the rule is comparable by Better).
	Key(s any) string
	// Better reports whether a is at least as good as b (a path in state a reaches everything b does).
	Better(a, b any) bool
	// Mergeable is false for rules whose state is the whole path (C).
	Mergeable() bool
	// InitBack, StepBack and Join run the rule from the bound end towards the start (bidirectional search):
	// StepBack advances by the relationship before the current node and the node before it; Join checks a forward
	// state and a backward state meeting at node meet.
	InitBack(end, start Elem) (any, bool)
	StepBack(s any, rel, node Elem) (any, bool)
	Join(f, b any, meet Elem) bool
}

// New builds the rule of a spec (checked by physical.RoundsConfig.Validate).
func New(r physical.RuleSpec) (Rule, error) {
	rels := r.Part == "rels"
	switch r.Kind {
	case "monotone":
		return &monotone{rels: rels, prop: r.Prop, asc: r.Order != "desc", strict: r.Strict}, nil
	case "budget":
		return &budget{rels: rels, prop: r.Prop, max: r.Max}, nil
	case "count":
		return &count{rels: rels, prop: r.Prop, op: r.Op, value: r.Value, max: int(r.Max)}, nil
	case "same_as_start":
		return &sameAsStart{prop: r.Prop}, nil
	case "differ_from_prev":
		return &differFromPrev{rels: rels, prop: r.Prop}, nil
	case "sequence":
		return &sequence{rels: rels, prop: r.Prop, pattern: r.Pattern}, nil
	case "simple":
		return simple{}, nil
	case "distinct_values":
		return &distinctValues{rels: rels, prop: r.Prop}, nil
	case "path_agg":
		return &pathAgg{rels: rels, prop: r.Prop, agg: r.Agg, op: r.Op, value: r.Value}, nil
	}
	return nil, fmt.Errorf("rounds: unknown rule %q", r.Kind)
}

// Cmp compares a op b with Cypher's semantics (null compares to nothing: false).
func Cmp(a any, op string, b any) bool {
	v, err := eval.Eval(&ir.Bin{Op: op, L: &ir.Lit{Val: a}, R: &ir.Lit{Val: b}}, nil)
	return err == nil && eval.Truthy(v)
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case int:
		return float64(x), true
	}
	return 0, false
}

// pick returns the element of a hop the rule reads.
func pick(rels bool, rel, node Elem) Elem {
	if rels {
		return rel
	}
	return node
}

// base gives the defaults of mergeable rules.
type base struct{}

func (base) Accept(any) bool      { return true }
func (base) Key(any) string       { return "" }
func (base) Better(_, _ any) bool { return true }
func (base) Mergeable() bool      { return true }

// ---- monotone (B) ----

// monotone keeps the last value; a lower last value is better when increasing (more continues), a higher one when decreasing.
type monotone struct {
	base
	rels, asc, strict bool
	prop              string
}

func (m *monotone) op(back bool) string {
	op := "<"
	if !m.strict {
		op = "<="
	}
	if m.asc == back {
		op = strings.Replace(op, "<", ">", 1)
	}
	return op
}

func (m *monotone) Init(start Elem) (any, bool) {
	if m.rels {
		return nil, true
	}
	v := start.val(m.prop)
	return v, v != nil
}

func (m *monotone) Step(s any, rel, node Elem) (any, bool) {
	v := pick(m.rels, rel, node).val(m.prop)
	if v == nil || (s != nil && !Cmp(s, m.op(false), v)) {
		return nil, false
	}
	return v, true
}

func (m *monotone) Better(a, b any) bool {
	switch {
	case a == nil:
		return true
	case b == nil:
		return false
	case m.asc:
		return Cmp(a, "<=", b)
	}
	return Cmp(a, ">=", b)
}

func (m *monotone) InitBack(end, _ Elem) (any, bool) { return m.Init(end) }
func (m *monotone) StepBack(s any, rel, node Elem) (any, bool) {
	v := pick(m.rels, rel, node).val(m.prop)
	if v == nil || (s != nil && !Cmp(s, m.op(true), v)) {
		return nil, false
	}
	return v, true
}

func (m *monotone) Join(f, b any, _ Elem) bool {
	if m.rels && f != nil && b != nil {
		return Cmp(f, m.op(false), b)
	}
	return true // nodes: both states hold the meeting node's value
}

// ---- budget (B) ----

// budget keeps the running sum; a lower sum is better.
type budget struct {
	base
	rels bool
	prop string
	max  float64
}

func (b *budget) Init(start Elem) (any, bool) {
	if b.rels {
		return 0.0, true
	}
	v, ok := num(start.val(b.prop))
	return v, ok && v <= b.max
}

func (b *budget) Step(s any, rel, node Elem) (any, bool) {
	v, ok := num(pick(b.rels, rel, node).val(b.prop))
	if !ok {
		return nil, false
	}
	sum := s.(float64) + v
	return sum, sum <= b.max
}

func (b *budget) Better(x, y any) bool                       { return x.(float64) <= y.(float64) }
func (b *budget) InitBack(end, _ Elem) (any, bool)           { return b.Init(end) }
func (b *budget) StepBack(s any, rel, node Elem) (any, bool) { return b.Step(s, rel, node) }
func (b *budget) Join(f, bk any, meet Elem) bool {
	sum := f.(float64) + bk.(float64)
	if !b.rels {
		v, _ := num(meet.val(b.prop)) // the meeting node is in both halves
		sum -= v
	}
	return sum <= b.max
}

// ---- count (B) ----

// count keeps how many elements matched; fewer is better.
type count struct {
	base
	rels  bool
	prop  string
	op    string
	value any
	max   int
}

func (c *count) match(e Elem) int {
	if Cmp(e.val(c.prop), c.op, c.value) {
		return 1
	}
	return 0
}

func (c *count) Init(start Elem) (any, bool) {
	if c.rels {
		return 0, true
	}
	n := c.match(start)
	return n, n <= c.max
}

func (c *count) Step(s any, rel, node Elem) (any, bool) {
	n := s.(int) + c.match(pick(c.rels, rel, node))
	return n, n <= c.max
}

func (c *count) Better(a, b any) bool                       { return a.(int) <= b.(int) }
func (c *count) InitBack(end, _ Elem) (any, bool)           { return c.Init(end) }
func (c *count) StepBack(s any, rel, node Elem) (any, bool) { return c.Step(s, rel, node) }
func (c *count) Join(f, b any, meet Elem) bool {
	n := f.(int) + b.(int)
	if !c.rels {
		n -= c.match(meet)
	}
	return n <= c.max
}

// ---- same_as_start (B) ----

// sameAsStart keeps the start's value (the same for every path of an input row).
type sameAsStart struct {
	base
	prop string
}

func (r *sameAsStart) Init(start Elem) (any, bool) {
	v := start.val(r.prop)
	return v, v != nil
}

func (r *sameAsStart) Step(s any, _, node Elem) (any, bool) { return s, Cmp(node.val(r.prop), "=", s) }
func (r *sameAsStart) InitBack(end, start Elem) (any, bool) {
	v := start.val(r.prop)
	return v, v != nil && Cmp(end.val(r.prop), "=", v)
}
func (r *sameAsStart) StepBack(s any, rel, node Elem) (any, bool) { return r.Step(s, rel, node) }
func (r *sameAsStart) Join(_, _ any, _ Elem) bool                 { return true }

// ---- differ_from_prev (B) ----

// differFromPrev keeps the previous value; states with different values do not merge.
type differFromPrev struct {
	base
	rels bool
	prop string
}

func (r *differFromPrev) Init(start Elem) (any, bool) {
	if r.rels {
		return nil, true
	}
	v := start.val(r.prop)
	return v, v != nil
}

func (r *differFromPrev) Step(s any, rel, node Elem) (any, bool) {
	v := pick(r.rels, rel, node).val(r.prop)
	if v == nil || (s != nil && !Cmp(s, "<>", v)) {
		return nil, false
	}
	return v, true
}

func (r *differFromPrev) Key(s any) string                           { return eval.KeyString(s) }
func (r *differFromPrev) InitBack(end, _ Elem) (any, bool)           { return r.Init(end) }
func (r *differFromPrev) StepBack(s any, rel, node Elem) (any, bool) { return r.Step(s, rel, node) }
func (r *differFromPrev) Join(f, b any, _ Elem) bool {
	if r.rels && f != nil && b != nil {
		return Cmp(f, "<>", b)
	}
	return true
}

// ---- sequence (B, walk semantics) ----

// sequence keeps the position in the repeated pattern; states at different positions do not merge.
type sequence struct {
	base
	rels    bool
	prop    string
	pattern []any
}

func (r *sequence) Init(start Elem) (any, bool) {
	if r.rels {
		return 0, true
	}
	if !Cmp(start.val(r.prop), "=", r.pattern[0]) {
		return nil, false
	}
	return 1 % len(r.pattern), true
}

func (r *sequence) Step(s any, rel, node Elem) (any, bool) {
	i := s.(int)
	if !Cmp(pick(r.rels, rel, node).val(r.prop), "=", r.pattern[i]) {
		return nil, false
	}
	return (i + 1) % len(r.pattern), true
}

func (r *sequence) Key(s any) string                      { return fmt.Sprint(s) }
func (r *sequence) InitBack(_, _ Elem) (any, bool)        { return nil, false }
func (r *sequence) StepBack(_ any, _, _ Elem) (any, bool) { return nil, false }
func (r *sequence) Join(_, _ any, _ Elem) bool            { return false }
func (r *sequence) Better(a, b any) bool                  { return a == b }

// ---- whole-path rules (C) ----

// wholePath gives the defaults of rules that never merge.
type wholePath struct{}

func (wholePath) Accept(any) bool                       { return true }
func (wholePath) Key(any) string                        { return "" }
func (wholePath) Better(_, _ any) bool                  { return false }
func (wholePath) Mergeable() bool                       { return false }
func (wholePath) InitBack(_, _ Elem) (any, bool)        { return nil, false }
func (wholePath) StepBack(_ any, _, _ Elem) (any, bool) { return nil, false }
func (wholePath) Join(_, _ any, _ Elem) bool            { return false }

// simple keeps the nodes of the path; a node may not appear twice.
type simple struct{ wholePath }

func (simple) Init(start Elem) (any, bool) { return []any{start.ID}, true }
func (simple) Step(s any, _, node Elem) (any, bool) {
	seen := s.([]any)
	for _, x := range seen {
		if x == node.ID {
			return nil, false
		}
	}
	return append(slices.Clone(seen), node.ID), true
}

// distinctValues keeps the values seen; a value may not appear twice.
type distinctValues struct {
	wholePath
	rels bool
	prop string
}

func (r *distinctValues) Init(start Elem) (any, bool) {
	if r.rels {
		return []string{}, true
	}
	v := start.val(r.prop)
	if v == nil {
		return nil, false
	}
	return []string{eval.KeyString(v)}, true
}

func (r *distinctValues) Step(s any, rel, node Elem) (any, bool) {
	v := pick(r.rels, rel, node).val(r.prop)
	if v == nil {
		return nil, false
	}
	k := eval.KeyString(v)
	seen := s.([]string)
	if slices.Contains(seen, k) {
		return nil, false
	}
	return append(slices.Clone(seen), k), true
}

// pathAgg keeps every value of the path and checks the aggregate when the path ends.
type pathAgg struct {
	wholePath
	rels  bool
	prop  string
	agg   string
	op    string
	value any
}

func (r *pathAgg) Init(start Elem) (any, bool) {
	if r.rels {
		return []any{}, true
	}
	return []any{start.val(r.prop)}, true
}

func (r *pathAgg) Step(s any, rel, node Elem) (any, bool) {
	return append(slices.Clone(s.([]any)), pick(r.rels, rel, node).val(r.prop)), true
}

func (r *pathAgg) Accept(s any) bool {
	vals := s.([]any)
	var agg any
	switch r.agg {
	case "distinct":
		seen := map[string]bool{}
		for _, v := range vals {
			if v != nil {
				seen[eval.KeyString(v)] = true
			}
		}
		agg = int64(len(seen))
	case "sum", "avg":
		sum, n := 0.0, 0
		for _, v := range vals {
			if f, ok := num(v); ok {
				sum += f
				n++
			}
		}
		if r.agg == "avg" {
			if n == 0 {
				return false
			}
			sum /= float64(n)
		}
		agg = sum
	case "min", "max":
		var best any
		for _, v := range vals {
			if v == nil {
				continue
			}
			if best == nil || (r.agg == "min" && Cmp(v, "<", best)) || (r.agg == "max" && Cmp(v, ">", best)) {
				best = v
			}
		}
		agg = best
	}
	return Cmp(agg, r.op, r.value)
}

// ---- composite ----

// Set is the rules of a RoundExpand; a state is one state per rule.
type Set []Rule

// NewSet builds the rules of specs.
func NewSet(specs []physical.RuleSpec) (Set, error) {
	var out Set
	for _, s := range specs {
		r, err := New(s)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (rs Set) Init(start Elem) ([]any, bool) {
	st := make([]any, len(rs))
	for i, r := range rs {
		var ok bool
		if st[i], ok = r.Init(start); !ok {
			return nil, false
		}
	}
	return st, true
}

func (rs Set) Step(st []any, rel, node Elem) ([]any, bool) {
	out := make([]any, len(rs))
	for i, r := range rs {
		var ok bool
		if out[i], ok = r.Step(st[i], rel, node); !ok {
			return nil, false
		}
	}
	return out, true
}

func (rs Set) InitBack(end, start Elem) ([]any, bool) {
	st := make([]any, len(rs))
	for i, r := range rs {
		var ok bool
		if st[i], ok = r.InitBack(end, start); !ok {
			return nil, false
		}
	}
	return st, true
}

func (rs Set) StepBack(st []any, rel, node Elem) ([]any, bool) {
	out := make([]any, len(rs))
	for i, r := range rs {
		var ok bool
		if out[i], ok = r.StepBack(st[i], rel, node); !ok {
			return nil, false
		}
	}
	return out, true
}

func (rs Set) Accept(st []any) bool {
	for i, r := range rs {
		if !r.Accept(st[i]) {
			return false
		}
	}
	return true
}

// Key is the merge key of a state (empty when every rule's states compare by Better).
func (rs Set) Key(st []any) string {
	var parts []string
	for i, r := range rs {
		if k := r.Key(st[i]); k != "" {
			parts = append(parts, fmt.Sprintf("%d=%s", i, k))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}

// Better reports whether state a is at least as good as b for every rule.
func (rs Set) Better(a, b []any) bool {
	for i, r := range rs {
		if !r.Better(a[i], b[i]) {
			return false
		}
	}
	return true
}

func (rs Set) Join(f, b []any, meet Elem) bool {
	for i, r := range rs {
		if !r.Join(f[i], b[i], meet) {
			return false
		}
	}
	return true
}
