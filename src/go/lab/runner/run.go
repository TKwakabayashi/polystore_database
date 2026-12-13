package runner

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"polystore_database/src/go/base/codec"
	"polystore_database/src/go/base/kind"
	"polystore_database/src/go/catalog"
	"polystore_database/src/go/data/migrate"
	"polystore_database/src/go/lab/opbench"
	"polystore_database/src/go/lab/workload"
	"polystore_database/src/go/query"
	"polystore_database/src/go/query/exec"
	"polystore_database/src/go/settings"
	"polystore_database/src/go/stores/conn"
	"polystore_database/src/go/stores/dbs"
)

// RunSpec runs the experiment in specPath and writes, under outDir/<date>_<name>/: runs.csv (one row per
// trial, with the Neo4j baseline when verifying), oracle.json (expected results, when verifying),
// migrations.csv, plans.txt, spans.csv (profile mode or store profiles), l4/*.json (store profiles),
// pprof/ (Pprof), and copies of the spec and options.
func RunSpec(ctx context.Context, cfg conn.Config, specPath, outDir string) (string, error) {
	s, err := LoadSpec(specPath)
	if err != nil {
		return "", err
	}
	name := s.Name
	if s.Mode == "opbench" {
		name = strings.TrimSuffix(filepath.Base(specPath), filepath.Ext(specPath))
	}
	dir := filepath.Join(outDir, time.Now().Format("20060102-150405")+"_"+name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if b, err := os.ReadFile(specPath); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "spec.json"), b, 0o644)
	}
	if s.Mode == "opbench" {
		return dir, opbench.Run(ctx, cfg, specPath, filepath.Join(dir, "opbench.csv"))
	}
	if b, err := json.MarshalIndent(struct {
		Plan any `json:"plan"`
		Exec any `json:"exec"`
	}{settings.Plan(), settings.Exec(exec.ModelBulk)}, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "options.json"), b, 0o644)
	}
	r := &specRun{s: s, cfg: cfg, dir: dir, runID: time.Now().Format("2006-01-02T15:04:05")}
	if s.PlacementOrder == "shuffle" {
		if s.Seed == 0 {
			s.Seed = time.Now().UnixNano()
		}
		r.rng = rand.New(rand.NewSource(s.Seed))
	}
	var closers []func()
	defer func() {
		for _, c := range closers {
			c()
		}
	}()
	open := func(name string, header []string) (*csv.Writer, error) {
		w, c, err := openCSV(filepath.Join(dir, name), header)
		if err == nil {
			closers = append(closers, c)
		}
		return w, err
	}
	if r.runs, err = open("runs.csv", runHeader); err != nil {
		return dir, err
	}
	if r.migs, err = open("migrations.csv", migrationHeader); err != nil {
		return dir, err
	}
	if s.Mode == "profile" || s.StoreProfile {
		if r.spans, err = open("spans.csv", spanHeader); err != nil {
			return dir, err
		}
	}
	if s.DockerProject != "" {
		if r.containers, err = open("containers.csv", containerHeader); err != nil {
			return dir, err
		}
	}
	if s.Background != nil {
		if r.background, err = open("background.csv", backgroundHeader); err != nil {
			return dir, err
		}
	}
	if s.usesRounds() {
		if r.rounds, err = open("rounds.csv", roundHeader); err != nil {
			return dir, err
		}
	}
	plans, err := os.Create(filepath.Join(dir, "plans.txt"))
	if err != nil {
		return dir, err
	}
	defer plans.Close()
	r.plans = plans

	if s.Consolidate {
		if _, err := migrate.Consolidate(cfg, s.Exclude, false); err != nil {
			return dir, fmt.Errorf("consolidate: %w", err)
		}
	}
	if r.base, err = catalog.LoadRecord(cfg.MappingPath()); err != nil {
		return dir, err
	}
	r.saved = map[string]oracleEntry{}
	if s.OracleFrom != "" {
		if r.loaded, err = loadOracle(s.OracleFrom); err != nil {
			return dir, err
		}
	}
	reg, err := conn.NewRegistry(ctx, cfg)
	if err != nil {
		return dir, err
	}
	r.reg, r.sess = reg, dbs.NewSession(reg)
	defer func() { _ = r.reg.Close(ctx) }() // coldStart may replace the registry
	if err := r.writeEnvironment(ctx); err != nil {
		fmt.Printf("environment.json: %v\n", err)
	}
	r.copyRecord("")
	defer r.copyRecord("_end")
	for _, w := range s.Workloads {
		if err := r.workload(ctx, w); err != nil {
			return dir, err
		}
	}
	return dir, nil
}

// specRun is the state of one RunSpec.
type specRun struct {
	s                *Spec
	cfg              conn.Config
	dir, runID       string
	runs, migs       *csv.Writer
	spans            *csv.Writer
	containers       *csv.Writer // with DockerProject
	background       *csv.Writer // with Background
	plans            *os.File
	base             *catalog.MappingDictionary
	reg              *conn.Registry // also used by the copies (key-value stores cannot be opened twice)
	sess             *dbs.Session
	oracle           map[string]string   // query/case -> hash of the expected rows (rowsHash)
	expected         map[string][]string // query/case -> the expected rows (canonRowList), when kept
	rounds           *csv.Writer         // with a rounds tuning
	loaded, saved    map[string]oracleEntry
	rng              *rand.Rand // shuffles placements (PlacementOrder shuffle)
	wname, qv, label string     // the condition being run (for rows and spans)
	params           map[string]string
}

func (r *specRun) workload(ctx context.Context, w string) error {
	s := r.s
	def := workload.Def(w)
	r.wname = w
	cypherOf := func(q, current string) string {
		if q == queryOfficial {
			c, _ := workload.OfficialQuery("ldbc_snb", w)
			return c
		}
		return current
	}
	// The baseline runs before any copy, on the data as it is (or comes from an earlier run's oracle.json). Neo4j
	// runs the spec's neo4j_cypher, else the workload's oracle Cypher (its rounds rules written in Cypher), else
	// the workload's Cypher.
	r.oracle, r.expected = map[string]string{}, map[string][]string{}
	oracleCypher, hasOracle := workload.OracleQuery(w)
	if s.OracleFrom != "" || (s.Verify && r.cfg.Neo4j != nil) {
		current, params0, _ := def(migrate.ModeGraphToRdb, false)
		for _, q := range s.Queries {
			for _, c := range s.Cases {
				r.qv, r.label, r.params = q, c.Label, mergeParams(params0, c.Params)
				cy := cypherOf(q, current)
				if s.OracleFrom != "" {
					r.useOracle(cy)
					continue
				}
				ncy := cy
				if hasOracle && q == queryCurrent {
					ncy = oracleCypher
				}
				if s.Neo4jCypher != "" {
					ncy = s.Neo4jCypher
				}
				if err := r.baseline(ctx, ncy, cy); err != nil {
					return err
				}
			}
		}
		if len(r.saved) > 0 {
			if err := writeOracle(r.dir, r.saved); err != nil {
				return err
			}
		}
	}
	places := slices.Clone(s.Placements)
	if r.rng != nil {
		r.rng.Shuffle(len(places), func(i, j int) { places[i], places[j] = places[j], places[i] })
		fmt.Printf("[%s] placement order: %s (seed %d)\n", w, strings.Join(places, ", "), s.Seed)
	}
	for _, place := range places {
		target, _ := placementStore(place)
		mode := migrate.ModeOf(kind.Neo4j, target)
		current, params0, wmigs := def(mode, target != kind.Neo4j)
		if len(s.Migrate) > 0 {
			wmigs = s.Migrations()
		}
		md := r.base
		if target != kind.Neo4j {
			if len(wmigs) == 0 {
				fmt.Printf("[%s] no properties to place on %s, skipped\n", w, target)
				continue
			}
			for i := range wmigs {
				wmigs[i].Mode, wmigs[i].DeleteSource = mode, false
			}
			copies := toCopy(r.base, wmigs, target)
			if len(copies) > 0 {
				res, err := migrate.RunWith(ctx, r.cfg, r.reg, copies)
				if err != nil {
					return fmt.Errorf("%s: copy to %s: %w", w, target, err)
				}
				for i, m := range res {
					_ = r.migs.Write([]string{r.runID, s.Name, w, target.String(), m.Entity, fmt.Sprint(copies[i].Properties),
						strconv.Itoa(m.Count), ms(m.Duration)})
				}
				r.migs.Flush()
				r.flushTarget(ctx, target, copies)
			}
			var err error
			if md, err = placedFor(r.base, wmigs); err != nil {
				return err
			}
		}
		for _, q := range s.Queries {
			for _, c := range s.Cases {
				r.qv, r.label, r.params = q, c.Label, mergeParams(params0, c.Params)
				cypher := cypherOf(q, current)
				popt, _ := s.Tunings[0].options(w, place, s.Models[0])
				writePlan(r.plans, md, popt, r.runID, w+"/"+q+"/"+c.Label, target.String(), cypher, r.params)
				for _, model := range s.Models {
					for _, t := range s.Tunings {
						if err := r.condition(ctx, md, place, target, model, t, cypher); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

// baseline runs neo4jCypher on Neo4j as is (warmup + trials) and keeps the hash of its rows for matching and
// for oracle.json (recorded under the workload's cypher).
func (r *specRun) baseline(ctx context.Context, neo4jCypher, cypher string) error {
	s := r.s
	key := r.qv + "/" + r.label
	for trial := -*s.Warmup + 1; trial <= *s.Trials; trial++ {
		mem := r.startMemory(ctx)
		tctx, cancel := context.WithTimeout(ctx, s.timeout)
		res, err := RunNeo4j(tctx, *r.cfg.Neo4j, neo4jCypher, toValuedParams(r.params))
		cancel()
		m := r.stopMemory(ctx, mem)
		st := runStatus(err)
		if trial > 0 || err != nil {
			r.row("neo4j", "cypher", "-", 0, 0, trial, res, "", st, m, "", "")
		}
		if err != nil {
			fmt.Printf("[%s/%s] neo4j: %v\n", r.wname, key, err)
			if !r.neo4jAlive(ctx) {
				return fmt.Errorf("neo4j does not answer%s: %w", r.containerState(ctx, "neo4j"), err)
			}
			return nil
		}
		h := rowsHash(res.Rows)
		r.oracle[key] = h
		e := oracleEntry{Workload: r.wname, Query: r.qv, Case: r.label, Cypher: cypher, Params: r.params,
			Rows: res.RowCount(), Hash: h}
		if s.OracleRows || s.usesRounds() {
			r.expected[key] = canonRowList(res.Rows)
		}
		if s.OracleRows {
			e.Canon = r.expected[key]
		}
		r.saved[oracleKey(r.wname, r.qv, r.label)] = e
	}
	r.runs.Flush()
	return nil
}

// condition runs one model x tuning on a placement: a cold start when the spec asks, warmup + trials (with the
// background load, if any) and the store-profile trial before the warmup or after the trials; container numbers
// are written before and after. A failed run is recorded with its status and ends the condition; a Neo4j that
// stopped answering ends the experiment.
func (r *specRun) condition(ctx context.Context, md *catalog.MappingDictionary, place string, target kind.Kind, model string, t Tuning, cypher string) error {
	s := r.s
	popt, eopt := t.options(r.wname, place, model)
	eopt.Breakdown = s.Mode == "profile"
	pl := target.String()
	sem := "" // how a rounds configuration's results relate to the Cypher's (runs.csv semantics)
	if c := popt.Physical.Rounds; c != nil {
		sem = c.Semantics().String()
	}
	if err := r.coldStart(ctx); err != nil {
		return fmt.Errorf("cold start: %w", err)
	}
	r.snapshotContainers(ctx, pl, model, t.Label, "before")
	defer r.snapshotContainers(ctx, pl, model, t.Label, "after")
	bg := r.newBackground(md, place, model, t)
	defer r.stopBackground(bg, pl, model, t.Label)
	if s.StoreProfile && s.StoreProfileFirst {
		if s.Background != nil && s.Background.WithProfile {
			bg.resume(ctx)
		}
		if err := r.storeProfiles(ctx, md, pl, model, t.Label, cypher, popt, eopt, true, bg); err != nil {
			return err
		}
	}
	bg.resume(ctx)
	var prof *profileSession
	for trial := -*s.Warmup + 1; trial <= *s.Trials; trial++ {
		if trial == 1 && s.Pprof {
			prof = startProfile(filepath.Join(r.dir, "pprof"),
				strings.Join([]string{r.wname, r.qv, r.label, pl, model, t.Label}, "_"))
		}
		mem := r.startMemory(ctx)
		tctx, cancel := context.WithTimeout(ctx, s.timeout)
		res, err := query.Run(tctx, r.sess, md, cypher, r.params, popt, eopt)
		cancel()
		m := r.stopMemory(ctx, mem)
		st := runStatus(err)
		match, recall := "", ""
		if want, ok := r.oracle[r.qv+"/"+r.label]; ok && err == nil {
			match, recall = compareRows(res.Rows, want, r.expected[r.qv+"/"+r.label])
		}
		if trial > 0 || err != nil {
			r.row(pl, model, t.Label, eopt.VectorSize, eopt.MaterializeChunkSize, trial, res, match, st, m, sem, recall)
			if r.spans != nil && err == nil {
				r.writeSpans(pl, model, t.Label, strconv.Itoa(trial), res)
			}
			if r.rounds != nil && err == nil {
				r.writeRounds(pl, model, t.Label, strconv.Itoa(trial), res)
			}
		}
		if err != nil {
			prof.Stop()
			r.runs.Flush()
			fmt.Printf("[%s/%s/%s @%s %s %s] %s: %v\n", r.wname, r.qv, r.label, target, model, t.Label, st, err)
			if !r.neo4jAlive(ctx) {
				return fmt.Errorf("neo4j does not answer%s: %w", r.containerState(ctx, "neo4j"), err)
			}
			return nil
		}
	}
	prof.Stop()
	r.runs.Flush()
	if s.StoreProfile && !s.StoreProfileFirst {
		return r.storeProfiles(ctx, md, pl, model, t.Label, cypher, popt, eopt, false, bg)
	}
	return nil
}

// storeProfiles runs the store-profile trial StoreProfileTrials times (trials l4, l4-2, ...). Before the warmup
// (first), every repeat after the first starts with a cold start when the spec asks for one; a running
// background load pauses around it.
func (r *specRun) storeProfiles(ctx context.Context, md *catalog.MappingDictionary, place, model, tuning, cypher string, popt query.PlanOptions, eopt exec.ExecOptions, first bool, bg *background) error {
	for k := 1; k <= r.s.StoreProfileTrials; k++ {
		if first && k > 1 && (len(r.s.ColdRestart) > 0 || r.s.DropOSCache) {
			running := bg != nil && bg.running
			bg.pause()
			if err := r.coldStart(ctx); err != nil {
				return fmt.Errorf("cold start: %w", err)
			}
			if running {
				bg.resume(ctx)
			}
		}
		trial := "l4"
		if k > 1 {
			trial = "l4-" + strconv.Itoa(k)
		}
		if err := r.storeProfile(ctx, md, place, model, tuning, trial, cypher, popt, eopt); err != nil {
			return err
		}
	}
	return nil
}

// storeProfile runs one store-profile trial (L4) and writes the stores' reports. A failed run is reported only.
func (r *specRun) storeProfile(ctx context.Context, md *catalog.MappingDictionary, place, model, tuning, trial, cypher string, popt query.PlanOptions, eopt exec.ExecOptions) error {
	eopt.Breakdown, eopt.StoreProfile = false, true
	if r.s.StoreProfileSerialKV {
		eopt.KVFetchParallelism = 1
	}
	tctx, cancel := context.WithTimeout(ctx, r.s.timeout)
	res, err := query.Run(tctx, r.sess, md, cypher, r.params, popt, eopt)
	cancel()
	if err != nil {
		fmt.Printf("[%s @%s %s] store profile: %v\n", r.wname, place, model, err)
		return nil
	}
	return r.writeStoreProfiles(place, model, tuning, trial, res)
}

// neo4jAlive reports whether Neo4j still answers.
func (r *specRun) neo4jAlive(ctx context.Context) bool {
	if r.cfg.Neo4j == nil {
		return true
	}
	tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := RunNeo4j(tctx, *r.cfg.Neo4j, "RETURN 1", nil)
	return err == nil
}

// writePlan writes the physical plan and native queries of a condition.
func writePlan(w *os.File, md *catalog.MappingDictionary, popt query.PlanOptions, runID, name, place, cypher string, params map[string]string) {
	fmt.Fprintf(w, "### %s %s @%s\n", runID, name, place)
	p, cat, err := query.Plan(cypher, params, md, popt)
	if err != nil {
		fmt.Fprintf(w, "(plan: %v)\n\n", err)
		return
	}
	fmt.Fprintf(w, "%s\n", query.RenderPlan(p, cat))
}

// runStatus is a run's status column.
func runStatus(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(err.Error(), "context deadline exceeded"):
		return "timeout"
	}
	return "error"
}

func mergeParams(base, over map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(over))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		out[k] = v
	}
	return out
}

// placedFor returns the runtime placement of a placement run: base with the migrated properties
// read from the migrations' destination only. The record file is not touched.
func placedFor(base *catalog.MappingDictionary, migs []migrate.MigrationConfig) (*catalog.MappingDictionary, error) {
	md := base
	for _, m := range migs {
		_, dest, err := migrate.ModeStores(m.Mode)
		if err != nil {
			return nil, err
		}
		if md, err = md.Placed(m.ObjType, m.Entity, m.Properties, dest.String()); err != nil {
			return nil, err
		}
	}
	return md, nil
}

// toCopy returns the migrations whose columns the record does not place on target yet; the others were copied or
// moved there earlier (a store prepared for a condition) and are read as they are.
func toCopy(md *catalog.MappingDictionary, migs []migrate.MigrationConfig, target kind.Kind) []migrate.MigrationConfig {
	var out []migrate.MigrationConfig
	for _, m := range migs {
		if md.CheckDatastore(m.ObjType, m.Entity, m.Properties, target.String()) {
			fmt.Printf("%s %v already on %s, copy skipped\n", m.Entity, m.Properties, target)
			continue
		}
		out = append(out, m)
	}
	return out
}

// flushTarget writes what a copy left in the destination's memory (memtables) to its files, so the reads that
// follow go through its caches and files as on a store loaded earlier.
func (r *specRun) flushTarget(ctx context.Context, target kind.Kind, copies []migrate.MigrationConfig) {
	start := time.Now()
	switch target {
	case kind.LevelDB, kind.RocksDB:
		kv, ok := r.reg.KV(target)
		f, can := kv.(conn.Flusher)
		if !ok || !can {
			return
		}
		var prefixes [][]byte
		for _, m := range copies {
			prefixes = append(prefixes, codec.EntityPrefix(m.Entity), codec.IndexPrefix(m.Entity))
		}
		if err := f.Flush(prefixes); err != nil {
			fmt.Printf("%s: flush: %v\n", target, err)
			return
		}
	case kind.Cassandra:
		r.flushCassandra(ctx)
	default:
		return
	}
	fmt.Printf("%s: flushed after the copy in %s\n", target, time.Since(start).Round(time.Millisecond))
}
