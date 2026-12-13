package cassandra

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/gocql/gocql"

	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"
)

// traceID keeps the id of a traced query.
type traceID struct{ id []byte }

func (t *traceID) Trace(id []byte) { t.id = id }

// Profile runs q with tracing on and reads the trace (session duration and events) from system_traces.
func (DB) Profile(ctx context.Context, reg *conn.Registry, q *stores.Query, in []stores.Key) (*result.StoreProfile, error) {
	sess, ok := reg.Cassandra()
	if !ok {
		return nil, fmt.Errorf("executor: widecolumn (cassandra) not connected")
	}
	t := q.TextBody()
	args := append([]any{}, t.Args...)
	if t.InArg >= 0 {
		args[t.InArg] = stores.StoredIDs(in)
	}
	tr := &traceID{}
	iter := sess.Query(t.Text, args...).WithContext(ctx).Trace(tr).Iter()
	var rows int64
	for iter.MapScan(map[string]any{}) {
		rows++
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("cql %q: %w", t.Text, err)
	}
	p := &result.StoreProfile{Store: "cassandra", Query: t.Text, Rows: rows}
	if tr.id == nil {
		return p, nil
	}
	// The trace is written asynchronously; wait briefly for the session row.
	var micros int
	for i := 0; i < 20; i++ {
		err := sess.Query(`SELECT duration FROM system_traces.sessions WHERE session_id = ?`, gocql.UUID(tr.id)).
			WithContext(ctx).Scan(&micros)
		if err == nil && micros > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.Time = time.Duration(micros) * time.Microsecond
	var events []map[string]any
	it := sess.Query(`SELECT activity, source_elapsed, thread FROM system_traces.events WHERE session_id = ?`,
		gocql.UUID(tr.id)).WithContext(ctx).Iter()
	for {
		m := map[string]any{}
		if !it.MapScan(m) {
			break
		}
		events = append(events, m)
	}
	_ = it.Close()
	p.Raw = map[string]any{"duration_us": micros, "events": events}
	p.Phases, p.PhaseTime = traceFold(events), result.PhaseSelf
	return p, nil
}

// digits are the numbers in trace activities, folded so that events of a kind group together.
var digits = regexp.MustCompile(`[0-9]+`)

// traceFold groups trace events by activity (numbers replaced by #). An event's time is the time on its
// thread since the thread's previous event, so a phase is the work that ended with that kind of event,
// summed over threads and partitions; Rows counts the events.
func traceFold(events []map[string]any) []result.Phase {
	last := map[string]int{}
	idx := map[string]int{}
	var ps []result.Phase
	for _, e := range events {
		act, _ := e["activity"].(string)
		th, _ := e["thread"].(string)
		el, _ := e["source_elapsed"].(int)
		key := digits.ReplaceAllString(act, "#")
		i, ok := idx[key]
		if !ok {
			i = len(ps)
			idx[key] = i
			ps = append(ps, result.Phase{Name: key})
		}
		if prev, ok := last[th]; ok && el >= prev {
			ps[i].Time += time.Duration(el-prev) * time.Microsecond
		}
		last[th] = el
		ps[i].Rows++
	}
	return ps
}

// CacheCounters reads the hits and requests of Cassandra's caches from system_views.caches (server-wide;
// stores.CacheCounter): <name>_hits and <name>_requests per cache.
func (DB) CacheCounters(ctx context.Context, reg *conn.Registry) (map[string]int64, error) {
	sess, ok := reg.Cassandra()
	if !ok {
		return nil, fmt.Errorf("executor: widecolumn (cassandra) not connected")
	}
	iter := sess.Query(`SELECT name, hit_count, request_count FROM system_views.caches`).WithContext(ctx).Iter()
	out := map[string]int64{}
	var name string
	var hits, reqs int64
	for iter.Scan(&name, &hits, &reqs) {
		out[name+"_hits"], out[name+"_requests"] = hits, reqs
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("cassandra system_views.caches: %w", err)
	}
	return out, nil
}

// CacheSummary sums the caches that serve reads (all but the counter cache). Data blocks are read through the
// OS page cache, which Cassandra does not count.
func (DB) CacheSummary(d map[string]int64) (hits, misses, readBytes int64) {
	for k, h := range d {
		name, ok := strings.CutSuffix(k, "_hits")
		if !ok || strings.Contains(name, "counter") {
			continue
		}
		hits += h
		misses += d[name+"_requests"] - h
	}
	return hits, misses, 0
}
