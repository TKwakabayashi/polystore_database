package runner

// background.go: another workload run in a loop during a condition (Spec.Background), through the same
// placement and model, as interference: with every property in Neo4j it reads them there, after a move it reads
// them from the destination. It pauses around cold starts (which reopen the connections) and resumes after.

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"polystore_database/src/go/base/kind"
	"polystore_database/src/go/catalog"
	"polystore_database/src/go/data/migrate"
	"polystore_database/src/go/lab/workload"
	"polystore_database/src/go/query"
	"polystore_database/src/go/query/exec"
)

// backgroundHeader are the columns of background.csv (one row per condition; seconds counts only the time it ran).
var backgroundHeader = []string{"run", "workload", "query", "case", "placement", "model", "tuning", "background",
	"clients", "runs", "errors", "seconds"}

// background is the spec's background load for one condition.
type background struct {
	r          *specRun
	md         *catalog.MappingDictionary
	cypher     string
	params     map[string]string
	popt       query.PlanOptions
	eopt       exec.ExecOptions
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	runs, errs atomic.Int64
	running    bool
	since      time.Time
	active     time.Duration
}

// newBackground prepares the spec's background load on md (nil when the spec has none); resume starts it.
func (r *specRun) newBackground(md *catalog.MappingDictionary, place, model string, t Tuning) *background {
	b := r.s.Background
	if b == nil {
		return nil
	}
	target, _ := placementStore(place)
	cypher, params0, _ := workload.Def(b.Workload)(migrate.ModeOf(kind.Neo4j, target), target != kind.Neo4j)
	popt, eopt := t.options(b.Workload, place, model)
	return &background{r: r, md: md, cypher: cypher, params: mergeParams(params0, b.Params), popt: popt, eopt: eopt}
}

// resume starts the clients on the runner's current connections.
func (b *background) resume(ctx context.Context) {
	if b == nil || b.running {
		return
	}
	bctx, cancel := context.WithCancel(ctx)
	b.cancel, b.running, b.since = cancel, true, time.Now()
	sess := b.r.sess
	for range b.r.s.Background.Clients {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			for bctx.Err() == nil {
				tctx, done := context.WithTimeout(bctx, b.r.s.timeout)
				_, err := query.Run(tctx, sess, b.md, b.cypher, b.params, b.popt, b.eopt)
				done()
				switch {
				case bctx.Err() != nil:
					return
				case err != nil:
					b.errs.Add(1)
				default:
					b.runs.Add(1)
				}
			}
		}()
	}
}

// pause stops the clients (before a cold start) and keeps the counts.
func (b *background) pause() {
	if b == nil || !b.running {
		return
	}
	b.cancel()
	b.wg.Wait()
	b.running = false
	b.active += time.Since(b.since)
}

// stopBackground stops the clients and writes their counts to background.csv.
func (r *specRun) stopBackground(b *background, place, model, tuning string) {
	if b == nil {
		return
	}
	b.pause()
	bs := r.s.Background
	_ = r.background.Write([]string{r.runID, r.wname, r.qv, r.label, place, model, tuning, bs.Workload,
		strconv.Itoa(bs.Clients), strconv.FormatInt(b.runs.Load(), 10), strconv.FormatInt(b.errs.Load(), 10),
		strconv.FormatFloat(b.active.Seconds(), 'f', 3, 64)})
	r.background.Flush()
}
