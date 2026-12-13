package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"polystore_database/src/go/base/kind"
	"polystore_database/src/go/catalog"
	"polystore_database/src/go/data/migrate"
	"polystore_database/src/go/query/physical"
)

func TestCanonRows(t *testing.T) {
	a := []map[string]any{{"x": 1, "y": "a"}, {"x": 2, "y": "b"}}
	b := []map[string]any{{"y": "b", "x": 2}, {"y": "a", "x": 1}}
	if canonRows(a) != canonRows(b) {
		t.Error("row order must not matter")
	}
	dup := []map[string]any{{"x": 1, "y": "a"}, {"x": 1, "y": "a"}}
	if canonRows(a) == canonRows(dup) {
		t.Error("multiplicity must matter")
	}
}

func TestCanonRowsFloat(t *testing.T) {
	a := []map[string]any{{"avg": 32.60430442511862}}
	b := []map[string]any{{"avg": 32.60430442511958}}
	if canonRows(a) != canonRows(b) {
		t.Error("rounding noise must compare equal")
	}
	c := []map[string]any{{"avg": 32.6044}}
	if canonRows(a) == canonRows(c) {
		t.Error("a real difference must not compare equal")
	}
}

func TestCanonRowsTime(t *testing.T) {
	at := time.Date(2012, 11, 1, 9, 0, 0, 0, time.FixedZone("x", 9*3600))
	if canonRows([]map[string]any{{"t": at}}) != canonRows([]map[string]any{{"t": at.UTC()}}) {
		t.Error("the same instant must compare equal across zones")
	}
}

// A Neo4j Date equals the executor's date (UTC midnight).
func TestCanonRowsDate(t *testing.T) {
	d := time.Date(1985, 11, 15, 0, 0, 0, 0, time.UTC)
	if canonRows([]map[string]any{{"d": neo4j.DateOf(d)}}) != canonRows([]map[string]any{{"d": d}}) {
		t.Error("a Date and its UTC midnight must compare equal")
	}
}

func TestRunStatus(t *testing.T) {
	for want, err := range map[string]error{
		"ok":      nil,
		"timeout": fmt.Errorf("wrapped: %w", context.DeadlineExceeded),
		"error":   errors.New("boom"),
	} {
		if got := runStatus(err); got != want {
			t.Errorf("%v: got %s, want %s", err, got, want)
		}
	}
}

func TestMergeParams(t *testing.T) {
	got := mergeParams(map[string]string{"a": "1", "b": "2"}, map[string]string{"b": "3"})
	if got["a"] != "1" || got["b"] != "3" {
		t.Errorf("%v", got)
	}
}

func TestToValuedParamsDate(t *testing.T) {
	if _, ok := toValuedParams(map[string]string{"d": "1985-01-01"})["d"].(neo4j.Date); !ok {
		t.Error("a date-only string must become neo4j.Date")
	}
}

// Integers in a list stay integers (also above 2^53); strings and floats stay as they are.
func TestToValuedParamsList(t *testing.T) {
	got, ok := toValuedParams(map[string]string{"ids": `[14, 9007199254740993, 1.5, "a"]`})["ids"].([]any)
	if !ok || len(got) != 4 {
		t.Fatalf("not a list: %#v", got)
	}
	if got[0] != int64(14) || got[1] != int64(9007199254740993) || got[2] != 1.5 || got[3] != "a" {
		t.Errorf("values differ: %#v", got)
	}
}

// Every spec under lab/specs loads.
func TestLoadSpecFiles(t *testing.T) {
	files, _ := filepath.Glob("../specs/*.json")
	if len(files) == 0 {
		t.Fatal("no specs")
	}
	for _, f := range files {
		s, err := LoadSpec(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if *s.Trials < 1 || len(s.Tunings) == 0 || len(s.Cases) == 0 || len(s.Queries) == 0 {
			t.Errorf("%s: defaults not filled: %+v", f, s)
		}
	}
}

func TestLoadSpecErrors(t *testing.T) {
	for name, body := range map[string]string{
		"no_name":       `{"workloads":["IS4"]}`,
		"bad_mode":      `{"name":"x","mode":"fast","workloads":["IS4"]}`,
		"bad_workload":  `{"name":"x","workloads":["NOPE"]}`,
		"bad_placement": `{"name":"x","workloads":["IS4"],"placements":["oracle"]}`,
		"bad_model":     `{"name":"x","workloads":["IS4"],"models":["x"]}`,
		"bad_timeout":   `{"name":"x","workloads":["IS4"],"timeout":"z"}`,
		"unknown_field": `{"name":"x","workloads":["IS4"],"nope":1}`,
		"dup_case":      `{"name":"x","workloads":["IS4"],"cases":[{"label":"a"},{"label":"a"}]}`,
		"bad_query":     `{"name":"x","workloads":["IS4"],"queries":["latest"]}`,
		"bad_migrate":   `{"name":"x","workloads":["IS4"],"migrate":[{"kind":"x","entity":"Person","props":["id"]}]}`,
		"no_official":   `{"name":"x","workloads":["AGG1"],"queries":["official"]}`,
		"bad_path":      `{"name":"x","workloads":["IS4"],"tunings":[{"path_preds":"eager"}]}`,
	} {
		p := filepath.Join(t.TempDir(), name+".json")
		_ = os.WriteFile(p, []byte(body), 0o644)
		if _, err := LoadSpec(p); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// A tuning sets the execution and planning options without touching settings.
func TestTuningOptions(t *testing.T) {
	off := false
	tu := Tuning{Vector: 7, Chunk: 3, Chunks: map[string]int{"mysql": 9}, Defer: &off}
	p, e := tu.options("IS4", "mongo", "vecstream")
	if e.VectorSize != 7 || e.MaterializeChunkSize != 3 || p.Logical.DeferPredicates || p.Physical.DeferPredicates {
		t.Errorf("options: %+v %+v", p, e)
	}
	if _, e := tu.options("IS4", "mysql", "bulk"); e.MaterializeChunkSize != 9 {
		t.Errorf("per-placement chunk: %d", e.MaterializeChunkSize)
	}
	if p, _ := (Tuning{PathPreds: "stepwise"}).options("IS4", "mongo", "bulk"); p.Physical.PathPredicates != physical.PathStepwise {
		t.Errorf("path_preds: %v", p.Physical.PathPredicates)
	}
}

func TestOracleRoundTrip(t *testing.T) {
	dir := t.TempDir()
	rows := []map[string]any{{"x": int64(1)}, {"x": int64(2)}}
	params := map[string]string{"id": "7"}
	saved := map[string]oracleEntry{oracleKey("W1", "current", "default"): {Workload: "W1", Query: "current",
		Case: "default", Cypher: "MATCH (n) RETURN n.x AS x", Params: params, Rows: 2, Hash: rowsHash(rows)}}
	if err := writeOracle(dir, saved); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadOracle(filepath.Join(dir, "oracle.json"))
	if err != nil {
		t.Fatal(err)
	}
	r := &specRun{loaded: loaded, wname: "W1", qv: "current", label: "default"}
	for _, c := range []struct {
		name   string
		cypher string
		params map[string]string
		want   bool
	}{
		{"same", "MATCH (n) RETURN n.x AS x", map[string]string{"id": "7"}, true},
		{"other cypher", "MATCH (n) RETURN n.y AS x", map[string]string{"id": "7"}, false},
		{"other params", "MATCH (n) RETURN n.x AS x", map[string]string{"id": "8"}, false},
	} {
		r.oracle, r.params = map[string]string{}, c.params
		r.useOracle(c.cypher)
		got, ok := r.oracle["current/default"]
		if ok != c.want {
			t.Errorf("%s: used = %v, want %v", c.name, ok, c.want)
		}
		if ok && got != rowsHash([]map[string]any{{"x": int64(2)}, {"x": int64(1)}}) {
			t.Errorf("%s: the hash must not depend on row order", c.name)
		}
	}
}

func TestToCopy(t *testing.T) {
	md, err := catalog.LoadMappingDictionary("../../../../datastore/datasets/ldbc_snb_sf1/mapping.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := md.AddDatastore(catalog.ObjEntity, "Person", []string{"firstName"}, "leveldb"); err != nil {
		t.Fatal(err)
	}
	migs := []migrate.MigrationConfig{
		{ObjType: catalog.ObjEntity, Entity: "Person", Properties: []string{"firstName"}},
		{ObjType: catalog.ObjEntity, Entity: "Person", Properties: []string{"firstName", "lastName"}},
		{ObjType: catalog.ObjEntity, Entity: "Tag", Properties: []string{"name"}},
	}
	got := toCopy(md, migs, kind.LevelDB)
	if len(got) != 2 || got[0].Properties[1] != "lastName" || got[1].Entity != "Tag" {
		t.Errorf("toCopy = %+v, want the migrations not already on leveldb", got)
	}
	if got := toCopy(md, migs, kind.MySQL); len(got) != 3 {
		t.Errorf("toCopy to mysql = %d migrations, want 3", len(got))
	}
}

func TestParseCgroup(t *testing.T) {
	out := "2587570176\n---\nanon 2438475776\nfile 128679936\nkernel 1000\n---\n" +
		"254:0 rbytes=837136384 wbytes=205627392 rios=43006 wios=26479 dbytes=0 dios=0\n" +
		"254:16 rbytes=100 wbytes=0 rios=2 wios=0 dbytes=0 dios=0\n"
	st, err := parseCgroup(out)
	if err != nil {
		t.Fatal(err)
	}
	want := cgroupStats{current: 2587570176, anon: 2438475776, file: 128679936, ioRBytes: 837136484, ioRIOs: 43008}
	if st != want {
		t.Errorf("parseCgroup = %+v, want %+v", st, want)
	}
	if _, err := parseCgroup("garbage"); err == nil {
		t.Error("a malformed output must be an error")
	}
}

func TestJVMFromValues(t *testing.T) {
	j, err := jvmFromValues(int64(65), float64(883), int64(79986768))
	if err != nil || j != (jvmStats{gc: 65, gcMS: 883, heapUsed: 79986768}) {
		t.Errorf("jvmFromValues = %+v, %v", j, err)
	}
	if _, err := jvmFromValues("x", int64(1), int64(1)); err == nil {
		t.Error("a non-number must be an error")
	}
}

func TestSpecChecks(t *testing.T) {
	base := `{"name": "x", "workloads": ["IC11"], %s}`
	for _, c := range []struct {
		body string
		ok   bool
	}{
		{`"cold_restart": ["neo4j"]`, false},
		{`"docker_project": "p", "cold_restart": ["neo4j"], "drop_os_cache": true`, true},
		{`"docker_project": "p", "cold_restart": ["redis"]`, false},
		{`"store_profile_first": true`, false},
		{`"store_profile": true, "store_profile_first": true`, true},
		{`"background": {"workload": "NOPE"}`, false},
		{`"background": {"workload": "IS1"}`, true},
		{`"verify": true, "oracle_from": "x.json"`, false},
	} {
		path := filepath.Join(t.TempDir(), "s.json")
		if err := os.WriteFile(path, []byte(fmt.Sprintf(base, c.body)), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := LoadSpec(path)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.body, err, c.ok)
		}
		if err == nil && s.Background != nil && s.Background.Clients != 1 {
			t.Errorf("%s: background clients = %d, want the default 1", c.body, s.Background.Clients)
		}
	}
}

func TestParseInspectKeepsNoSecrets(t *testing.T) {
	out := `[{"Image": "sha256:abc", "Config": {"Image": "neo4j:5", "Cmd": ["neo4j"],
		"Env": ["NEO4J_AUTH=neo4j/secret", "MYSQL_ROOT_PASSWORD=root", "NEO4J_server_memory_pagecache_size=1G",
			"MAX_HEAP_SIZE=1G", "PATH=/usr/bin"]},
		"HostConfig": {"Memory": 6442450944, "NanoCpus": 0}}]`
	c, err := parseInspect(out)
	if err != nil {
		t.Fatal(err)
	}
	if c.Image != "neo4j:5" || c.ImageID != "sha256:abc" || c.MemoryLimit != 6442450944 {
		t.Errorf("parseInspect = %+v", c)
	}
	want := []string{"NEO4J_server_memory_pagecache_size=1G", "MAX_HEAP_SIZE=1G"}
	if fmt.Sprint(c.Env) != fmt.Sprint(want) {
		t.Errorf("env = %v, want only the memory settings %v", c.Env, want)
	}
	if _, err := parseInspect(`[]`); err == nil {
		t.Error("no container must be an error")
	}
}

func TestStoreProfileTrials(t *testing.T) {
	for _, c := range []struct {
		body string
		want int
	}{
		{`"store_profile": true`, 1},
		{`"store_profile": true, "store_profile_trials": 3`, 3},
		{`"store_profile_trials": 3`, -1},
		{`"store_profile": true, "store_profile_trials": -2`, -1},
	} {
		path := filepath.Join(t.TempDir(), "s.json")
		if err := os.WriteFile(path, []byte(`{"name": "x", "workloads": ["IC11"], `+c.body+`}`), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := LoadSpec(path)
		switch {
		case c.want < 0 && err == nil:
			t.Errorf("%s: want an error", c.body)
		case c.want >= 0 && (err != nil || s.StoreProfileTrials != c.want):
			t.Errorf("%s: trials %v, err %v, want %d", c.body, s, err, c.want)
		}
	}
}

func TestNewSpecOptions(t *testing.T) {
	for _, c := range []struct {
		body string
		ok   bool
	}{
		{`"placement_order": "shuffle", "seed": 7`, true},
		{`"placement_order": "random"`, false},
		{`"store_profile_serial_kv": true`, false},
		{`"store_profile": true, "store_profile_serial_kv": true`, true},
		{`"background": {"workload": "IS1", "with_profile": true}`, true},
	} {
		path := filepath.Join(t.TempDir(), "s.json")
		if err := os.WriteFile(path, []byte(`{"name": "x", "workloads": ["IC11"], `+c.body+`}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSpec(path); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.body, err, c.ok)
		}
	}
}

func TestProcMemory(t *testing.T) {
	maxRSS, _, _ := procMemory()
	if maxRSS < 1<<20 {
		t.Errorf("peak resident memory %d bytes, want at least 1 MiB", maxRSS)
	}
}

func TestRoundsTuning(t *testing.T) {
	for _, c := range []struct {
		body string
		ok   bool
	}{
		{`"tunings": [{"path_preds": "rounds"}]`, true},
		{`"tunings": [{"path_preds": "rounds", "rounds": {"k": 3, "rules": [{"kind": "simple"}]}}]`, true},
		{`"tunings": [{"path_preds": "post", "rounds": {"k": 3}}]`, false},
		{`"tunings": [{"path_preds": "rounds", "rounds": {"k": 2, "rules": [{"kind": "monotone"}]}}]`, false},
		{`"tunings": [{"path_preds": "rounds", "rounds": {"output": "all"}}]`, false},
		{`"tunings": [{"path_preds": "rounds", "rounds": {"kk": 2}}]`, false},
		{`"oracle_rows": true, "verify": true`, true},
	} {
		path := filepath.Join(t.TempDir(), "s.json")
		if err := os.WriteFile(path, []byte(`{"name": "x", "workloads": ["RB1"], `+c.body+`}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSpec(path); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.body, err, c.ok)
		}
	}
	// path_preds rounds takes the workload's configuration unless the tuning gives one.
	p, _ := (Tuning{PathPreds: "rounds"}).options("RB1", "leveldb", "bulk")
	if p.Physical.PathPredicates != physical.PathRounds || p.Physical.Rounds == nil || len(p.Physical.Rounds.Rules) != 1 {
		t.Errorf("workload default: %v %+v", p.Physical.PathPredicates, p.Physical.Rounds)
	}
	// The tuning's fields are written over the workload's: k only keeps the rules; a list replaces the workload's.
	p, _ = (Tuning{PathPreds: "rounds", Rounds: json.RawMessage(`{"k": 4}`)}).options("RB1", "leveldb", "bulk")
	if c := p.Physical.Rounds; c == nil || c.K != 4 || len(c.Rules) != 1 || c.Rules[0].Prop != "creationDate" {
		t.Errorf("k override: %+v", c)
	}
	p, _ = (Tuning{PathPreds: "rounds", Rounds: json.RawMessage(`{"rules": []}`)}).options("RB1", "leveldb", "bulk")
	if c := p.Physical.Rounds; c == nil || c.K != 1 || len(c.Rules) != 0 {
		t.Errorf("rules removed: %+v", c)
	}
	p, _ = (Tuning{PathPreds: "rounds", Rounds: json.RawMessage(`{"rules": [{"kind": "simple"}]}`)}).options("RB1", "leveldb", "bulk")
	if c := p.Physical.Rounds; c == nil || len(c.Rules) != 1 || c.Rules[0].Kind != "simple" || c.Rules[0].Prop != "" || c.Rules[0].Part != "nodes" {
		t.Errorf("rules replaced: %+v", c)
	}
	p, _ = (Tuning{PathPreds: "rounds", Rounds: json.RawMessage(`{"k": 3}`)}).options("RBI1", "leveldb", "bulk")
	if c := p.Physical.Rounds; c == nil || c.K != 3 || c.Output != "distance" || !c.Bidirectional {
		t.Errorf("RBI1 k override: %+v", c)
	}
	if p, _ := (Tuning{PathPreds: "rounds"}).options("IS4", "mongo", "bulk"); p.Physical.Rounds != nil {
		t.Errorf("a workload without a configuration: %+v", p.Physical.Rounds)
	}
	if p, _ := (Tuning{PathPreds: "stepwise"}).options("RB1", "mongo", "bulk"); p.Physical.Rounds != nil {
		t.Errorf("stepwise: %+v", p.Physical.Rounds)
	}
	if h := runHeader[len(runHeader)-3:]; h[0] != "semantics" || h[1] != "recall" || h[2] != "rows_hash" {
		t.Errorf("runs.csv ends with %v", h)
	}
}

func TestCompareRows(t *testing.T) {
	rows := func(ids ...int) []map[string]any {
		var out []map[string]any
		for _, i := range ids {
			out = append(out, map[string]any{"f.id": int64(i)})
		}
		return out
	}
	exp := rows(1, 2, 2, 3)
	want := rowsHash(exp)
	for _, c := range []struct {
		got           []map[string]any
		exp           []string
		match, recall string
	}{
		{rows(3, 2, 1, 2), canonRowList(exp), "true", "1"},
		{rows(1, 2, 3, 2), nil, "true", ""},
		{rows(2, 1), canonRowList(exp), "subset", "0.5000"},
		{rows(2, 2, 2), canonRowList(exp), "false", "0.5000"},
		{rows(4), canonRowList(exp), "false", "0.0000"},
		{rows(1), nil, "false", ""},
	} {
		m, r := compareRows(c.got, want, c.exp)
		if m != c.match || r != c.recall {
			t.Errorf("%v: %s %s, want %s %s", c.got, m, r, c.match, c.recall)
		}
	}
}
