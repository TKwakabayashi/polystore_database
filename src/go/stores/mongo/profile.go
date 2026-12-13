package mongo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"

	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"
)

// Profile runs q under explain (executionStats): the plan with documents examined and returned.
func (DB) Profile(ctx context.Context, reg *conn.Registry, q *stores.Query, in []stores.Key) (*result.StoreProfile, error) {
	db, ok := reg.Mongo()
	if !ok {
		return nil, fmt.Errorf("executor: mongo not connected")
	}
	p := q.PipelineBody()
	if p.OnDatabase {
		return nil, nil // a database aggregation ($documents) has no collection to explain
	}
	cmd := bson.D{
		{Key: "explain", Value: bson.D{{Key: "aggregate", Value: p.Collection}, {Key: "pipeline", Value: inPipeline(p, in)}, {Key: "cursor", Value: bson.D{}}}},
		{Key: "verbosity", Value: "executionStats"},
	}
	var raw bson.Raw
	if err := db.RunCommand(ctx, cmd).Decode(&raw); err != nil {
		return nil, fmt.Errorf("mongo %s explain: %w", p.Collection, err)
	}
	js, err := bson.MarshalExtJSON(raw, false, false)
	if err != nil {
		return nil, err
	}
	out := &result.StoreProfile{Store: "mongo", Query: p.Collection, Raw: json.RawMessage(js)}
	var doc map[string]any
	if json.Unmarshal(js, &doc) == nil {
		if st := findStats(doc); st != nil {
			out.Rows = num(st["nReturned"])
			out.DBHits = num(st["totalDocsExamined"]) + num(st["totalKeysExamined"])
			out.Time = time.Duration(num(st["executionTimeMillis"])) * time.Millisecond
		}
		out.Phases, out.PhaseTime = explainPhases(doc), result.PhaseInclusive
	}
	return out, nil
}

// findStats returns the first executionStats object in an explain result.
func findStats(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		if st, ok := x["executionStats"].(map[string]any); ok {
			return st
		}
		for _, c := range x {
			if st := findStats(c); st != nil {
				return st
			}
		}
	case []any:
		for _, c := range x {
			if st := findStats(c); st != nil {
				return st
			}
		}
	}
	return nil
}

func num(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

// wtCache are the WiredTiger cache counters (serverStatus wiredTiger.cache) CacheCounters reads.
var wtCache = []string{"pages requested from the cache", "pages read into cache", "bytes read into cache"}

// CacheCounters reads the WiredTiger cache counters (server-wide; stores.CacheCounter).
func (DB) CacheCounters(ctx context.Context, reg *conn.Registry) (map[string]int64, error) {
	db, ok := reg.Mongo()
	if !ok {
		return nil, fmt.Errorf("executor: mongo not connected")
	}
	var raw bson.Raw
	if err := db.RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Decode(&raw); err != nil {
		return nil, fmt.Errorf("mongo serverStatus: %w", err)
	}
	out := make(map[string]int64, len(wtCache))
	for _, k := range wtCache {
		if v, err := raw.LookupErr("wiredTiger", "cache", k); err == nil {
			if n, ok := v.AsInt64OK(); ok {
				out[k] = n
			}
		}
	}
	return out, nil
}

// CacheSummary: misses are the pages read into the cache, hits the other page requests, and bytes the bytes
// read into the cache.
func (DB) CacheSummary(d map[string]int64) (hits, misses, readBytes int64) {
	misses = d["pages read into cache"]
	return d["pages requested from the cache"] - misses, misses, d["bytes read into cache"]
}

// explainPhases turns an explain into phases: the stages of the query that reads the collection (inputs
// included, milliseconds as estimated by MongoDB), then the pipeline stages that run after it.
func explainPhases(doc map[string]any) []result.Phase {
	var ps []result.Phase
	var walk func(n map[string]any, depth int)
	walk = func(n map[string]any, depth int) {
		name, _ := n["stage"].(string)
		ps = append(ps, result.Phase{Name: name, Depth: depth, Rows: num(n["nReturned"]),
			Time: time.Duration(num(n["executionTimeMillisEstimate"])) * time.Millisecond,
			Hits: num(n["docsExamined"]) + num(n["keysExamined"])})
		for _, k := range []string{"inputStage", "outerStage", "innerStage"} {
			if c, ok := n[k].(map[string]any); ok {
				walk(c, depth+1)
			}
		}
		if cs, ok := n["inputStages"].([]any); ok {
			for _, c := range cs {
				if m, ok := c.(map[string]any); ok {
					walk(m, depth+1)
				}
			}
		}
	}
	if st := findStats(doc); st != nil {
		if root, ok := st["executionStages"].(map[string]any); ok {
			walk(root, 0)
		}
	}
	stages, _ := doc["stages"].([]any)
	for _, sv := range stages {
		m, ok := sv.(map[string]any)
		if !ok {
			continue
		}
		for k := range m {
			if strings.HasPrefix(k, "$") && k != "$cursor" {
				ps = append(ps, result.Phase{Name: k, Rows: num(m["nReturned"]),
					Time: time.Duration(num(m["executionTimeMillisEstimate"])) * time.Millisecond})
			}
		}
	}
	return ps
}
