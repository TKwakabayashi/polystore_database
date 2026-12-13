package stores

import (
	"context"
	"time"

	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores/conn"
)

// Report is what one store call measured (L3): FirstRow is from sending to the first row, Receive the
// rest of the reception (the receiver's work excluded), Decode turning raw values into executor values.
// Bytes is the size of the raw values received (PayloadSize). Profile is the store's own report (L4), set
// only when asked and the database is a Profiler.
type Report struct {
	FirstRow, Receive, Decode time.Duration
	Rows                      int
	Bytes                     int64
	Profile                   *result.StoreProfile
}

// Profiler is a database that reports how it runs a query (L4). It runs q once more for the report (the
// rows are not returned), so profiles are taken in a trial of their own. The report run comes first, so it
// meets the cache as the query would.
type Profiler interface {
	Profile(ctx context.Context, reg *conn.Registry, q *Query, in []Key) (*result.StoreProfile, error)
}

// CacheCounter is a database whose cache activity is read from server-wide counters (InnoDB buffer pool,
// WiredTiger cache, Cassandra caches, the key-value stores' block caches). For a profile, the session reads
// them before and after the report run, holding off the database's other profiled calls so they do not mix,
// and sets the difference on the report (StoreProfile.Cache and the summary from CacheSummary).
type CacheCounter interface {
	CacheCounters(ctx context.Context, reg *conn.Registry) (map[string]int64, error)
	// CacheSummary turns a difference of the counters into cache hits, misses and bytes read from files.
	CacheSummary(delta map[string]int64) (hits, misses, readBytes int64)
}

// PayloadSize estimates the bytes of a raw driver value: the length of strings and byte slices, 8 for numbers
// and times, the sum of the parts for lists and maps. It tells how much a call carried, not the wire bytes.
func PayloadSize(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return int64(len(x))
	case []byte:
		return int64(len(x))
	case bool:
		return 1
	case []any:
		var n int64
		for _, e := range x {
			n += PayloadSize(e)
		}
		return n
	case map[string]any:
		var n int64
		for k, e := range x {
			n += int64(len(k)) + PayloadSize(e)
		}
		return n
	}
	return 8
}
