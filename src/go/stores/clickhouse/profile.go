package clickhouse

import (
	"context"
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
	err := streamClickHouse(ch.Context(ctx, ch.WithQueryID(qid)), reg, q, in, func([]any) error { return nil })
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
	return p, nil
}
