package mysql

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"polystore_database/src/go/query/result"
	"polystore_database/src/go/stores"
	"polystore_database/src/go/stores/conn"
	"polystore_database/src/go/stores/internal/sqlq"
)

// rootStats reads the top operator's "actual time=first..last rows=n" from EXPLAIN ANALYZE.
var rootStats = regexp.MustCompile(`actual time=[0-9.e+-]+?\.\.([0-9.e+-]+) rows=([0-9.e+-]+)`)

// Profile runs q under EXPLAIN ANALYZE: the iterator tree with actual times and rows.
func (DB) Profile(ctx context.Context, reg *conn.Registry, q *stores.Query, in []stores.Key) (*result.StoreProfile, error) {
	db, ok := reg.MySQL()
	if !ok {
		return nil, fmt.Errorf("executor: mysql not connected")
	}
	t := q.TextBody()
	text, args := sqlq.ExpandIn(t.Text, t.Args, t.InArg, stores.StoredList(in))
	var out string
	if err := db.QueryRowContext(ctx, "EXPLAIN ANALYZE "+text, args...).Scan(&out); err != nil {
		return nil, fmt.Errorf("sql %q: %w", text, err)
	}
	p := &result.StoreProfile{Store: "mysql", Query: text, Raw: strings.Split(strings.TrimSpace(out), "\n")}
	p.Time, p.Rows = analyzeRoot(out)
	p.Phases, p.PhaseTime = analyzePhases(out), result.PhaseInclusive
	return p, nil
}

// iterStats reads an iterator line of EXPLAIN ANALYZE: its name, then "actual time=first..last rows=n loops=l".
var iterStats = regexp.MustCompile(`^( *)-> (.*?)(?: +\(cost=[^)]*\))?(?: +\(actual time=[0-9.e+-]+?\.\.([0-9.e+-]+) rows=([0-9.e+-]+) loops=([0-9]+)\))?(?: +\(never executed\))?$`)

// analyzePhases turns the iterator tree into phases: time is the last row's time times the loops (inputs
// included), rows the rows over all loops. Iterators that never ran keep 0.
func analyzePhases(out string) []result.Phase {
	var ps []result.Phase
	for _, line := range strings.Split(out, "\n") {
		m := iterStats.FindStringSubmatch(strings.TrimRight(line, " "))
		if m == nil {
			continue
		}
		ph := result.Phase{Name: m[2], Depth: len(m[1]) / 4}
		if m[3] != "" {
			last, _ := strconv.ParseFloat(m[3], 64)
			rows, _ := strconv.ParseFloat(m[4], 64)
			loops, _ := strconv.ParseFloat(m[5], 64)
			ph.Time = time.Duration(last * loops * float64(time.Millisecond))
			ph.Rows = int64(rows * loops)
		}
		ps = append(ps, ph)
	}
	return ps
}

// analyzeRoot reads the top operator's last-row time and rows from EXPLAIN ANALYZE output (times may be
// written like 250e-6).
func analyzeRoot(out string) (time.Duration, int64) {
	m := rootStats.FindStringSubmatch(out)
	if m == nil {
		return 0, 0
	}
	var d time.Duration
	var rows int64
	if ms, err := strconv.ParseFloat(m[1], 64); err == nil {
		d = time.Duration(ms * float64(time.Millisecond))
	}
	if n, err := strconv.ParseFloat(m[2], 64); err == nil {
		rows = int64(n)
	}
	return d, rows
}

// bufferPoolStatus are the server-wide InnoDB counters CacheCounters reads.
var bufferPoolStatus = []string{"Innodb_buffer_pool_read_requests", "Innodb_buffer_pool_reads",
	"Innodb_buffer_pool_read_ahead", "Innodb_data_read"}

// CacheCounters reads the InnoDB buffer pool counters (server-wide; stores.CacheCounter).
func (DB) CacheCounters(ctx context.Context, reg *conn.Registry) (map[string]int64, error) {
	db, ok := reg.MySQL()
	if !ok {
		return nil, fmt.Errorf("executor: mysql not connected")
	}
	rows, err := db.QueryContext(ctx, "SHOW GLOBAL STATUS WHERE Variable_name IN ('"+strings.Join(bufferPoolStatus, "', '")+"')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int64, len(bufferPoolStatus))
	for rows.Next() {
		var name, val string
		if err := rows.Scan(&name, &val); err != nil {
			return nil, err
		}
		if n, err := strconv.ParseInt(val, 10, 64); err == nil {
			out[name] = n
		}
	}
	return out, rows.Err()
}

// CacheSummary: hits are logical page reads served by the buffer pool, misses the pages read from files, and
// bytes the data read from files.
func (DB) CacheSummary(d map[string]int64) (hits, misses, readBytes int64) {
	misses = d["Innodb_buffer_pool_reads"]
	return d["Innodb_buffer_pool_read_requests"] - misses, misses, d["Innodb_data_read"]
}
