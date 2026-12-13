package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"polystore_database/src/go/base/id"
	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"
)

// profileEvents are the per-query counters Profile reads from query_log.ProfileEvents: ClickHouse's own caches
// (marks, uncompressed blocks; the latter is off by default), bytes read from files (served by the OS page cache
// or the disk) and bytes the OS read from the disk.
var profileEvents = []string{"MarkCacheHits", "MarkCacheMisses", "UncompressedCacheHits", "UncompressedCacheMisses",
	"ReadBufferFromFileDescriptorReadBytes", "OSReadChars", "OSReadBytes", "SelectedMarks"}

// Profile runs q with a query id and reads its row from system.query_log (rows and bytes read, duration, cache
// and file read counters).
func (DB) Profile(ctx context.Context, reg *conn.Registry, q *stores.Query, in []stores.Key) (*result.StoreProfile, error) {
	db, ok := reg.ClickHouse()
	if !ok {
		return nil, fmt.Errorf("executor: clickhouse not connected")
	}
	qid := id.New().String()
	qctx := ch.Context(ctx, ch.WithQueryID(qid), ch.WithSettings(ch.Settings{"log_processors_profiles": 1}))
	err := streamClickHouse(qctx, reg, q, in, func([]any) error { return nil })
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		return nil, fmt.Errorf("clickhouse flush logs: %w", err)
	}
	var readRows, readBytes, resultRows, memory uint64
	var durMS uint64
	var text string
	events := make([]uint64, len(profileEvents))
	cols := ""
	dst := []any{&readRows, &readBytes, &resultRows, &memory, &durMS, &text}
	for i, e := range profileEvents {
		cols += fmt.Sprintf(", ProfileEvents['%s']", e)
		dst = append(dst, &events[i])
	}
	err = db.QueryRowContext(ctx, `SELECT read_rows, read_bytes, result_rows, memory_usage, query_duration_ms, query`+cols+`
		FROM system.query_log WHERE query_id = ? AND type = 'QueryFinish' LIMIT 1`, qid).Scan(dst...)
	if err != nil {
		return nil, fmt.Errorf("clickhouse query_log: %w", err)
	}
	p := &result.StoreProfile{Store: "clickhouse", Query: strings.TrimSpace(text), Rows: int64(resultRows),
		DBHits: int64(readRows), Time: time.Duration(durMS) * time.Millisecond, Cache: map[string]int64{},
		Raw: map[string]any{"read_rows": readRows, "read_bytes": readBytes, "result_rows": resultRows,
			"memory_usage": memory, "query_duration_ms": durMS}}
	for i, e := range profileEvents {
		p.Cache[e] = int64(events[i])
	}
	p.CacheHits = p.Cache["MarkCacheHits"] + p.Cache["UncompressedCacheHits"]
	p.CacheMisses = p.Cache["MarkCacheMisses"] + p.Cache["UncompressedCacheMisses"]
	p.ReadBytes = p.Cache["ReadBufferFromFileDescriptorReadBytes"]
	if ps, err := processorPhases(ctx, db, qid); err != nil {
		p.Raw.(map[string]any)["processors_error"] = err.Error()
	} else {
		p.Phases, p.PhaseTime = ps, result.PhaseSelf
	}
	return p, nil
}

// processorPhases reads the query's processors from system.processors_profile_log, one phase per processor
// name: the time it worked (parallel copies summed), the rows and bytes it put out and how many copies ran.
func processorPhases(ctx context.Context, db *sql.DB, qid string) ([]result.Phase, error) {
	rows, err := db.QueryContext(ctx, `SELECT name, sum(elapsed_us), sum(output_rows), sum(output_bytes), count()
		FROM system.processors_profile_log WHERE query_id = ? GROUP BY name ORDER BY sum(elapsed_us) DESC`, qid)
	if err != nil {
		return nil, fmt.Errorf("clickhouse processors_profile_log: %w", err)
	}
	defer rows.Close()
	var ps []result.Phase
	for rows.Next() {
		var name string
		var us, outRows, outBytes, n uint64
		if err := rows.Scan(&name, &us, &outRows, &outBytes, &n); err != nil {
			return nil, err
		}
		ps = append(ps, result.Phase{Name: name, Time: time.Duration(us) * time.Microsecond, Rows: int64(outRows),
			Bytes: int64(outBytes), Hits: int64(n)})
	}
	return ps, rows.Err()
}
