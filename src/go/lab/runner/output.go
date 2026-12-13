package runner

import (
	"encoding/csv"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"polystore_database/src/go/query/result"
)

var (
	runHeader = append(append([]string{"run", "spec", "workload", "query", "case", "params", "placement", "model", "tuning", "vector",
		"chunk", "trial", "rows", "plan_ms", "exec_ms", "round_trips", "trips_by_store", "exec_kind", "match", "status"}, memHeader...),
		"semantics", "recall", "rows_hash")
	roundHeader = []string{"run", "workload", "query", "case", "placement", "model", "tuning", "trial", "step", "call", "round",
		"side", "k", "frontier", "nodes", "paths", "fetched", "kept", "ends", "ms", "excluded", "graph_ms", "fetch_ms", "coord_ms",
		"fetch_ms_by_store"}
	migrationHeader = []string{"run", "spec", "workload", "placement", "entity", "properties", "rows", "ms"}
	spanHeader      = []string{"run", "workload", "query", "case", "placement", "model", "tuning", "trial", "span", "parent",
		"level", "kind", "store", "rows_in", "rows_out", "round_trips", "ns", "db_hits", "cache_hits", "cache_misses", "read_bytes", "cpu_ns",
		"bytes", "detail"}
)

// row writes one trial to runs.csv. match is true / false / subset (every row expected, fewer rows); semantics is
// how a rounds configuration's results relate to the Cypher's (exact / walk / subset / approx); recall is the share
// of expected rows found (when the expected rows are kept); rows_hash identifies the result (the start of rowsHash),
// so conditions without an oracle can be compared with each other.
func (r *specRun) row(place, model, tuning string, vec, chunk, trial int, res result.Result, match, status string, m memStats,
	semantics, recall string) {
	b, _ := json.Marshal(r.params) // keys sorted
	_ = r.runs.Write(append(append([]string{r.runID, r.s.Name, r.wname, r.qv, r.label, string(b), place, model, tuning,
		strconv.Itoa(vec), strconv.Itoa(chunk), strconv.Itoa(trial), strconv.Itoa(res.RowCount()), ms(res.PlanTime),
		ms(res.ExecTime), strconv.FormatInt(res.RoundTrips, 10), formatTrips(res.StoreTrips), res.ExecKind, match, status},
		m.cols()...), semantics, recall, shortHash(res, status)))
}

func shortHash(res result.Result, status string) string {
	if status != "ok" {
		return ""
	}
	return rowsHash(res.Rows)[:16]
}

// writeRounds writes the rounds of every RoundExpand of a trial to rounds.csv.
func (r *specRun) writeRounds(place, model, tuning, trial string, res result.Result) {
	head := []string{r.runID, r.wname, r.qv, r.label, place, model, tuning, trial}
	for _, st := range res.Steps {
		for _, rm := range st.Rounds {
			stores := slices.Sorted(maps.Keys(rm.Fetched))
			fetched := make([]string, len(stores))
			fetchBy := make([]string, len(stores))
			for i, k := range stores {
				fetched[i] = k + ":" + strconv.Itoa(rm.Fetched[k])
				fetchBy[i] = k + ":" + ms(rm.FetchBy[k])
			}
			_ = r.rounds.Write(append(slices.Clone(head), strconv.Itoa(st.Step), strconv.Itoa(rm.Call),
				strconv.Itoa(rm.Round), rm.Side, strconv.Itoa(rm.K), strconv.Itoa(rm.Frontier), strconv.Itoa(rm.Nodes),
				strconv.Itoa(rm.Paths), strings.Join(fetched, ";"), strconv.Itoa(rm.Kept), strconv.Itoa(rm.Ends), ms(rm.Duration),
				strconv.Itoa(rm.Excluded), ms(rm.Graph), ms(rm.Fetch), ms(max(rm.Duration-rm.Graph-rm.Fetch, 0)),
				strings.Join(fetchBy, ";")))
		}
	}
	r.rounds.Flush()
}

// writeSpans writes one L3 span per executed operator (leaf to root; the query is span 0) and, under each
// operator that queried a store, its store calls' first row / receive / decode times (summed over calls) and
// store_wall: the time at least one call was open, with the bytes received.
func (r *specRun) writeSpans(place, model, tuning, trial string, res result.Result) {
	head := []string{r.runID, r.wname, r.qv, r.label, place, model, tuning, trial}
	row := func(cols ...string) {
		_ = r.spans.Write(append(append(append([]string{}, head...), cols...), "", "", "", "", "", ""))
	}
	row("0", "", "L2", "query", "", "", strconv.Itoa(res.RowCount()), strconv.FormatInt(res.RoundTrips, 10), ns(res.ExecTime), "")
	for _, st := range res.Steps {
		sid := strconv.Itoa(st.Step)
		row(sid, "0", "L3", st.Op, st.Store, strconv.Itoa(st.InRows), strconv.Itoa(st.OutRows),
			strconv.FormatInt(st.RoundTrips, 10), ns(st.Duration), "")
		if st.FirstRow+st.Receive+st.Decode == 0 {
			continue
		}
		for i, part := range []struct {
			kind string
			d    time.Duration
		}{{"first_row", st.FirstRow}, {"receive", st.Receive}, {"decode", st.Decode}} {
			row(sid+"."+strconv.Itoa(i+1), sid, "L3", part.kind, st.Store, "", "", "", ns(part.d), "")
		}
		_ = r.spans.Write(append(append([]string{}, head...), sid+".4", sid, "L3", "store_wall", st.Store, "", "", "",
			ns(st.StoreWall), "", "", "", "", "", strconv.FormatInt(st.Bytes, 10), ""))
	}
	r.spans.Flush()
}

// writeStoreProfiles writes the stores' reports (L4) of a profiled trial: one span per store query under its
// operator (trial "l4", "l4-2", ..., with the store's cache hits / misses and bytes read from files; detail is
// what its phases' times cover), one span per phase under it (kind phase<depth>, detail the phase's name), and the
// raw output per operator to l4/<condition>[_<trial>].json.
func (r *specRun) writeStoreProfiles(place, model, tuning, trial string, res result.Result) error {
	type stepOut struct {
		Step     int                   `json:"step"`
		Op       string                `json:"op"`
		Desc     string                `json:"desc"`
		Profiles []result.StoreProfile `json:"profiles"`
	}
	var out []stepOut
	head := []string{r.runID, r.wname, r.qv, r.label, place, model, tuning, trial}
	for _, st := range res.Steps {
		if len(st.Profiles) == 0 {
			continue
		}
		sid := strconv.Itoa(st.Step)
		for i, p := range st.Profiles {
			_ = r.spans.Write(append(append([]string{}, head...), sid+".p"+strconv.Itoa(i+1), sid, "L4", "store_profile",
				p.Store, "", strconv.FormatInt(p.Rows, 10), "", ns(p.Time), strconv.FormatInt(p.DBHits, 10),
				strconv.FormatInt(p.CacheHits, 10), strconv.FormatInt(p.CacheMisses, 10), strconv.FormatInt(p.ReadBytes, 10),
				cpuCol(p.CPU), "", p.PhaseTime))
			pid := sid + ".p" + strconv.Itoa(i+1)
			for j, ph := range p.Phases {
				_ = r.spans.Write(append(append([]string{}, head...), pid+"."+strconv.Itoa(j+1), pid, "L4",
					"phase"+strconv.Itoa(ph.Depth), p.Store, "", strconv.FormatInt(ph.Rows, 10), "", ns(ph.Time),
					strconv.FormatInt(ph.Hits, 10), "", "", "", "", strconv.FormatInt(ph.Bytes, 10), ph.Name))
			}
		}
		out = append(out, stepOut{st.Step, st.Op, st.Desc, st.Profiles})
	}
	r.spans.Flush()
	if len(out) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(r.dir, "l4"), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	parts := []string{r.wname, r.qv, r.label, place, model, tuning}
	if trial != "l4" {
		parts = append(parts, trial)
	}
	name := strings.Join(parts, "_") + ".json"
	return os.WriteFile(filepath.Join(r.dir, "l4", name), b, 0o644)
}

// cpuCol is the cpu_ns column: empty when the store did not tell.
func cpuCol(d time.Duration) string {
	if d == 0 {
		return ""
	}
	return ns(d)
}

func formatTrips(byStore map[string]int64) string {
	keys := make([]string, 0, len(byStore))
	for k := range byStore {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + strconv.FormatInt(byStore[k], 10)
	}
	return strings.Join(parts, ";")
}

func openCSV(path string, header []string) (*csv.Writer, func(), error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, err
	}
	w := csv.NewWriter(f)
	_ = w.Write(header)
	return w, func() { w.Flush(); f.Close() }, nil
}

func ms(d time.Duration) string {
	return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 3, 64)
}

func ns(d time.Duration) string { return strconv.FormatInt(d.Nanoseconds(), 10) }
