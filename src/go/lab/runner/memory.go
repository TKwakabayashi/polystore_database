package runner

// memory.go: memory use around one trial, read outside the timed run: the coordinator's Go heap (allocation,
// peak, GC) and process memory (peak resident since start; current resident on Linux, which includes RocksDB's
// C++ memory), and Neo4j's JVM (GC count and time, heap used) through dbms.queryJmx, which Community has.

import (
	"context"
	"fmt"
	"runtime"
	"runtime/metrics"
	"strconv"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

// memHeader are the runs.csv columns of memStats.
var memHeader = []string{"go_alloc_mb", "go_heap_peak_mb", "go_gc", "go_gc_pause_ms", "neo4j_gc", "neo4j_gc_ms", "neo4j_heap_mb",
	"proc_maxrss_mb", "proc_rss_mb"}

// memStats is one trial's memory use. Columns stay empty when a side was not read.
type memStats struct {
	goOK                    bool
	goAllocMB, goHeapPeakMB float64
	goGC                    uint32
	goGCPauseMS             float64
	jvmOK                   bool
	jvmGC, jvmGCMS          int64
	jvmHeapMB               float64
	procMaxRSSMB, procRSSMB float64 // peak since the process started; current after the trial (Linux)
	procRSSOK               bool
}

func (m memStats) cols() []string {
	out := make([]string, len(memHeader))
	if m.goOK {
		out[0], out[1] = fmtMB(m.goAllocMB), fmtMB(m.goHeapPeakMB)
		out[2], out[3] = strconv.FormatUint(uint64(m.goGC), 10), strconv.FormatFloat(m.goGCPauseMS, 'f', 3, 64)
	}
	if m.jvmOK {
		out[4], out[5], out[6] = strconv.FormatInt(m.jvmGC, 10), strconv.FormatInt(m.jvmGCMS, 10), fmtMB(m.jvmHeapMB)
	}
	if m.goOK && m.procMaxRSSMB > 0 {
		out[7] = fmtMB(m.procMaxRSSMB)
	}
	if m.procRSSOK {
		out[8] = fmtMB(m.procRSSMB)
	}
	return out
}

func fmtMB(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) }

func mb(b uint64) float64 { return float64(b) / (1 << 20) }

// jvmStats are Neo4j's JVM counters: GC collections and their milliseconds summed over the collectors, and the
// heap in use.
type jvmStats struct{ gc, gcMS, heapUsed int64 }

const jvmQuery = `CALL dbms.queryJmx('java.lang:type=GarbageCollector,*') YIELD attributes
WITH sum(attributes.CollectionCount.value) AS gc, sum(attributes.CollectionTime.value) AS ms
CALL dbms.queryJmx('java.lang:type=Memory') YIELD attributes
RETURN gc, ms, attributes.HeapMemoryUsage.value.properties.used AS used`

// jvmFromValues reads the values of jvmQuery (integers, or floats from sum).
func jvmFromValues(gc, ms, used any) (jvmStats, error) {
	var out jvmStats
	for _, f := range []struct {
		v   any
		dst *int64
	}{{gc, &out.gc}, {ms, &out.gcMS}, {used, &out.heapUsed}} {
		switch x := f.v.(type) {
		case int64:
			*f.dst = x
		case float64:
			*f.dst = int64(x)
		default:
			return out, fmt.Errorf("jmx: unexpected value %T", f.v)
		}
	}
	return out, nil
}

// jvm reads Neo4j's JVM counters through the runner's connection.
func (r *specRun) jvm(ctx context.Context) (jvmStats, error) {
	d, ok := r.reg.Neo4j()
	if !ok {
		return jvmStats{}, fmt.Errorf("neo4j not connected")
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sess := d.NewSession(tctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeRead})
	defer sess.Close(context.WithoutCancel(tctx))
	res, err := sess.Run(tctx, jvmQuery, nil)
	if err != nil {
		return jvmStats{}, err
	}
	rec, err := res.Single(tctx)
	if err != nil {
		return jvmStats{}, err
	}
	gc, _ := rec.Get("gc")
	ms, _ := rec.Get("ms")
	used, _ := rec.Get("used")
	return jvmFromValues(gc, ms, used)
}

// memProbe follows one trial: Go's counters and Neo4j's JVM counters before it, and the peak of the Go heap
// (live and unswept objects) sampled every 5 ms during it.
type memProbe struct {
	before     runtime.MemStats
	jvm0       jvmStats
	jvmErr     error
	stop, done chan struct{}
	peak       uint64
}

func (r *specRun) startMemory(ctx context.Context) *memProbe {
	p := &memProbe{stop: make(chan struct{}), done: make(chan struct{})}
	p.jvm0, p.jvmErr = r.jvm(ctx)
	runtime.ReadMemStats(&p.before)
	go p.sample()
	return p
}

func (p *memProbe) sample() {
	defer close(p.done)
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	read := func() {
		metrics.Read(s)
		if s[0].Value.Kind() == metrics.KindUint64 {
			p.peak = max(p.peak, s[0].Value.Uint64())
		}
	}
	t := time.NewTicker(5 * time.Millisecond)
	defer t.Stop()
	read()
	for {
		select {
		case <-p.stop:
			read()
			return
		case <-t.C:
			read()
		}
	}
}

// stopMemory ends the probe and returns the trial's memory use.
func (r *specRun) stopMemory(ctx context.Context, p *memProbe) memStats {
	close(p.stop)
	<-p.done
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	m := memStats{goOK: true, goAllocMB: mb(after.TotalAlloc - p.before.TotalAlloc), goHeapPeakMB: mb(p.peak),
		goGC: after.NumGC - p.before.NumGC, goGCPauseMS: float64(after.PauseTotalNs-p.before.PauseTotalNs) / 1e6}
	maxRSS, rss, ok := procMemory()
	m.procMaxRSSMB, m.procRSSMB, m.procRSSOK = mb(maxRSS), mb(rss), ok
	if p.jvmErr == nil {
		if j, err := r.jvm(ctx); err == nil {
			m.jvmOK = true
			m.jvmGC, m.jvmGCMS, m.jvmHeapMB = j.gc-p.jvm0.gc, j.gcMS-p.jvm0.gcMS, mb(uint64(max(j.heapUsed, 0)))
		}
	}
	return m
}
