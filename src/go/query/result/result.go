// Package result holds the result and the measurements of one query execution.
package result

import "time"

// StepMetric measures one physical operator (all iteration models; summed over batches).
type StepMetric struct {
	Step            int           // execution order (leaf to root)
	Op              string        // operator kind (StoreQuery[neo4j], Sort, ...)
	Desc            string        // the plan's Describe, to match steps with the plan
	Store           string        // the store queried (empty for coordinator operators)
	Duration        time.Duration // time spent in the operator
	InRows          int           // input rows
	OutRows         int           // output (intermediate) rows
	OutRowsExpanded int64         // output rows with weighted rows expanded (the real count, with variable-length duplicates)
	RoundTrips      int64         // queries the operator sent to stores

	// L3 breakdown of the operator's store calls (ExecOptions.Breakdown): sending to the first row,
	// receiving the rest, and decoding values, summed over the calls (parallel calls overlap, so the sum can
	// exceed Duration). StoreWall is the time at least one of the operator's store calls was open (overlaps
	// counted once); Duration minus StoreWall is the executor's own work. Bytes is the size of the values
	// received, estimated from the drivers' values (not the bytes on the wire).
	FirstRow, Receive, Decode time.Duration
	StoreWall                 time.Duration
	Bytes                     int64
	// Profiles are the stores' own reports (L4, ExecOptions.StoreProfile), one per store call.
	Profiles []StoreProfile
	// Rounds are the rounds of a RoundExpand (one sequence per call of the operator).
	Rounds []RoundMetric
}

// RoundMetric is one round of a RoundExpand.
type RoundMetric struct {
	Call     int            `json:"call"`     // the operator's call in the run (batches in batched models)
	Round    int            `json:"round"`    // 1, 2, … within the call
	Side     string         `json:"side"`     // forward, or backward in a bidirectional search
	K        int            `json:"k"`        // hops of the round query
	Frontier int            `json:"frontier"` // partial paths the round extends
	Nodes    int            `json:"nodes"`    // distinct frontier nodes sent to Neo4j
	Excluded int            `json:"excluded"` // nodes or relationships the round query kept out of its paths
	Paths    int            `json:"paths"`    // paths the round query returned
	Fetched  map[string]int `json:"fetched"`  // element values read, per store
	Kept     int            `json:"kept"`     // partial paths kept for the next round
	Ends     int            `json:"ends"`     // rows emitted in the round
	Duration time.Duration  `json:"duration_ns"`
	// Graph is the round query on Neo4j, Fetch reading element values from their stores (per store in
	// FetchBy); the rest of Duration is the coordinator's work (conditions, rules, frontier).
	Graph   time.Duration            `json:"graph_ns"`
	Fetch   time.Duration            `json:"fetch_ns"`
	FetchBy map[string]time.Duration `json:"fetch_by_ns,omitempty"`
}

// StoreProfile is a store's own report on one query (L4): Neo4j PROFILE, MySQL EXPLAIN ANALYZE,
// MongoDB explain. Rows, DBHits and Time are the summable numbers (0 when the store does not give them);
// Raw is the store's output as is (saved as JSON).
type StoreProfile struct {
	Store  string        `json:"store"`
	Query  string        `json:"query"`
	Rows   int64         `json:"rows"`
	DBHits int64         `json:"db_hits"`
	Time   time.Duration `json:"time_ns"`
	Raw    any           `json:"raw"`
	// CacheHits and CacheMisses are lookups in the store's own cache during the run (Neo4j page cache, InnoDB
	// buffer pool, WiredTiger cache, ClickHouse mark cache, Cassandra key / row / chunk caches, RocksDB block
	// cache) and ReadBytes the bytes it read from files below that cache (from the OS page cache or the disk).
	// Units are the store's (pages, blocks, marks), so compare them within a store. Cache holds the counters
	// they come from. 0 when the store does not tell.
	CacheHits   int64            `json:"cache_hits"`
	CacheMisses int64            `json:"cache_misses"`
	ReadBytes   int64            `json:"read_bytes"`
	Cache       map[string]int64 `json:"cache,omitempty"`
	// CPU is the store's CPU time for the query, when it tells (Neo4j started with db.track_query_cpu_time).
	CPU time.Duration `json:"cpu_ns,omitempty"`
	// Phases are the parts of the store's work as it reports them, in plan order (parents before children).
	// PhaseTime says what a phase's Time covers: PhaseInclusive (its inputs included), PhaseSelf (its own
	// work only; parallel workers summed) or empty when the store gives no times per phase.
	Phases    []Phase `json:"phases,omitempty"`
	PhaseTime string  `json:"phase_time,omitempty"`
}

// PhaseTime values.
const (
	PhaseInclusive = "inclusive"
	PhaseSelf      = "self"
)

// Phase is one part of a store's work on a query (L4): an operator of its plan (Neo4j, MySQL, MongoDB,
// ClickHouse), a kind of trace event (Cassandra) or a step of a key-value read. Hits are the store's units of
// work (db hits, keys or documents examined, keys read); fields the store does not give stay 0.
type Phase struct {
	Name  string        `json:"name"`
	Depth int           `json:"depth"` // nesting in the store's plan, 0 at the top
	Time  time.Duration `json:"time_ns"`
	Rows  int64         `json:"rows"`
	Hits  int64         `json:"hits"`
	Bytes int64         `json:"bytes"`
}

// Result is the result and the measurements of one query execution. PlanTime is parsing and
// planning, ExecTime is execution; TotalLatency is their sum. VectorWidth is set only for the
// vectorized, stream and vecstream models.
type Result struct {
	Rows        []map[string]interface{}
	PlanTime    time.Duration
	ExecTime    time.Duration
	Steps       []StepMetric
	RoundTrips  int64            // queries sent to stores
	StoreTrips  map[string]int64 // RoundTrips per store (store.Kind name -> count)
	VectorWidth int              // vectorized, stream and vecstream only (0 otherwise)
	Engine      string           // engine name
	ExecKind    string           // how it ran (ExecStructured / ExecVerbatim)
}

// How a query ran. Verbatim sent the original Cypher to Neo4j without a plan: it runs the same in every placement and has no Steps.
const (
	ExecStructured = "structured"
	ExecVerbatim   = "verbatim"
)

// RowCount is the number of result rows.
func (r Result) RowCount() int { return len(r.Rows) }

// TotalLatency is planning plus execution.
func (r Result) TotalLatency() time.Duration { return r.PlanTime + r.ExecTime }

// SumStepTime is the total operator time.
func (r Result) SumStepTime() time.Duration {
	var s time.Duration
	for _, st := range r.Steps {
		s += st.Duration
	}
	return s
}
