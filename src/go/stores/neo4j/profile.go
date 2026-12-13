package neo4j

import (
	"context"
	"fmt"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"polystore_database/src/go/base/id"
	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"
)

// probeKey is the transaction metadata key that finds a profiled query in SHOW TRANSACTIONS.
const probeKey = "polystore_probe"

// Profile runs q under PROFILE: the plan tree with rows and db hits per operator. Page cache hits and faults
// come from SHOW TRANSACTIONS, read from another session while the query's transaction is still open:
// Community's PROFILE reports no page cache numbers (Enterprise's per-operator numbers stay in the tree and in
// Cache as profile_page_cache_*).
func (DB) Profile(ctx context.Context, reg *conn.Registry, q *stores.Query, in []stores.Key) (*result.StoreProfile, error) {
	d, err := driver(reg)
	if err != nil {
		return nil, err
	}
	sess := d.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeRead})
	defer sess.Close(context.WithoutCancel(ctx))
	text := q.TextBody().Text
	probe := id.New().String()
	tx, err := sess.BeginTransaction(ctx, neo4j.WithTxMetadata(map[string]any{probeKey: probe}))
	if err != nil {
		return nil, fmt.Errorf("cypher %q: %w", text, err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) // read only: nothing to commit
	res, err := tx.Run(ctx, "PROFILE "+text, graphParams(q, in))
	if err != nil {
		return nil, fmt.Errorf("cypher %q: %w", text, err)
	}
	// Pull the rows: discarding them fails for some plans ("This result has not been materialised yet").
	for res.Next(ctx) {
	}
	if err := res.Err(); err != nil {
		return nil, fmt.Errorf("cypher %q: %w", text, err)
	}
	sum, err := res.Consume(ctx)
	if err != nil {
		return nil, fmt.Errorf("cypher %q: %w", text, err)
	}
	p := &result.StoreProfile{Store: "neo4j", Query: text, Time: sum.ResultAvailableAfter() + sum.ResultConsumedAfter()}
	var ops planSums
	if plan := sum.Profile(); plan != nil {
		p.Rows = plan.Records()
		p.Raw = profileTree(plan, &ops, 0)
		p.DBHits = ops.dbHits
		p.Phases, p.PhaseTime = ops.phases, result.PhaseSelf
	}
	hits, faults, cpu, err := transactionPages(ctx, d, probe)
	if err != nil {
		return nil, err
	}
	p.CacheHits, p.CacheMisses, p.CPU = hits, faults, cpu
	p.Cache = map[string]int64{"page_hits": hits, "page_faults": faults,
		"profile_page_cache_hits": ops.pageHits, "profile_page_cache_misses": ops.pageMisses}
	return p, nil
}

// transactionPages reads the page cache hits and faults of the open transaction tagged with probe, and its CPU
// time (0 unless Neo4j was started with db.track_query_cpu_time=true; Community cannot change it at run time).
func transactionPages(ctx context.Context, d neo4j.DriverWithContext, probe string) (hits, faults int64, cpu time.Duration, err error) {
	sess := d.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeRead})
	defer sess.Close(context.WithoutCancel(ctx))
	res, err := sess.Run(ctx, "SHOW TRANSACTIONS YIELD metaData, pageHits, pageFaults, cpuTime WHERE metaData."+probeKey+
		" = $probe RETURN pageHits, pageFaults, cpuTime", map[string]any{"probe": probe})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("show transactions: %w", err)
	}
	rec, err := res.Single(ctx)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("show transactions: %w", err)
	}
	h, _ := rec.Get("pageHits")
	f, _ := rec.Get("pageFaults")
	hits, _ = h.(int64)
	faults, _ = f.(int64)
	if c, _ := rec.Get("cpuTime"); c != nil {
		if dur, ok := c.(neo4j.Duration); ok {
			cpu = time.Duration(dur.Seconds)*time.Second + time.Duration(dur.Nanos)
		}
	}
	return hits, faults, cpu, nil
}

// planSums are the profiled plan's totals and its operators as phases (time is the operator's own, in
// nanoseconds as Neo4j reports it; 0 when the runtime does not time operators).
type planSums struct {
	dbHits, pageHits, pageMisses int64
	phases                       []result.Phase
}

// profileTree turns a profiled plan into maps (for JSON) and sums its numbers into s (each operator reports its own).
func profileTree(n neo4j.ProfiledPlan, s *planSums, depth int) map[string]any {
	s.phases = append(s.phases, result.Phase{Name: n.Operator(), Depth: depth, Time: time.Duration(n.Time()),
		Rows: n.Records(), Hits: n.DbHits()})
	s.dbHits += n.DbHits()
	s.pageHits += n.PageCacheHits()
	s.pageMisses += n.PageCacheMisses()
	m := map[string]any{"operator": n.Operator(), "rows": n.Records(), "db_hits": n.DbHits(),
		"page_cache_hits": n.PageCacheHits(), "page_cache_misses": n.PageCacheMisses(), "time": n.Time(),
		"identifiers": n.Identifiers(), "arguments": n.Arguments()}
	var kids []any
	for _, c := range n.Children() {
		kids = append(kids, profileTree(c, s, depth+1))
	}
	if len(kids) > 0 {
		m["children"] = kids
	}
	return m
}
