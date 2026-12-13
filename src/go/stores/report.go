package stores

import (
	"context"
	"time"

	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores/conn"
)

// Report is what one store call measured (L3): FirstRow is from sending to the first row, Receive the
// rest of the reception (the receiver's work excluded), Decode turning raw values into executor values.
// Profile is the store's own report (L4), set only when asked and the database is a Profiler.
type Report struct {
	FirstRow, Receive, Decode time.Duration
	Rows                      int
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
