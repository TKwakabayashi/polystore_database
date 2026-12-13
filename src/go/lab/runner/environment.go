package runner

// environment.go: environment.json, the setup a run measured, so that a result can be compared with the
// conditions it ran under: the Go runtime, the docker VM, each store container (image, memory limit, command,
// memory settings from its environment; never passwords), the stores' memory settings as they report them, and
// the key-value block caches.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"go.mongodb.org/mongo-driver/bson"

	"polystore_database/src/go/catalog/stats"
)

// envPrefixes are the container environment variables recorded (memory settings only; the others may hold secrets).
var envPrefixes = []string{"NEO4J_server_memory", "NEO4J_dbms_memory", "NEO4J_db_memory", "MAX_HEAP_SIZE", "HEAP_NEWSIZE"}

type containerEnv struct {
	Image       string   `json:"image"`
	ImageID     string   `json:"image_id"`
	MemoryLimit int64    `json:"memory_limit"` // bytes; 0 = none
	NanoCPUs    int64    `json:"nano_cpus"`    // 0 = no limit
	Cmd         []string `json:"cmd"`
	Env         []string `json:"env"`
}

// writeEnvironment writes environment.json. Parts that cannot be read are left out (their errors are recorded).
func (r *specRun) writeEnvironment(ctx context.Context) error {
	env := map[string]any{"time": time.Now().Format(time.RFC3339)}
	gogc, gomem := os.Getenv("GOGC"), os.Getenv("GOMEMLIMIT")
	env["go"] = map[string]any{"version": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
		"num_cpu": runtime.NumCPU(), "gomaxprocs": runtime.GOMAXPROCS(0), "GOGC": gogc, "GOMEMLIMIT": gomem,
		"memory_limit": debug.SetMemoryLimit(-1)}
	kv := map[string]int{"leveldb_block_cache_mb": 8, "rocksdb_block_cache_mb": 256}
	if c := r.cfg.KV; c != nil {
		if c.LevelDBBlockCacheMB > 0 {
			kv["leveldb_block_cache_mb"] = c.LevelDBBlockCacheMB
		}
		if c.RocksDBBlockCacheMB > 0 {
			kv["rocksdb_block_cache_mb"] = c.RocksDBBlockCacheMB
		}
	}
	env["kv"] = kv
	if r.rng != nil {
		env["placement_order"] = map[string]any{"order": "shuffle", "seed": r.s.Seed}
	}
	if r.s.DockerProject != "" {
		env["docker"] = r.dockerInfo(ctx)
		cs := map[string]any{}
		for _, s := range r.runningServices(ctx) {
			if c, err := r.inspectContainer(ctx, s); err == nil {
				cs[s] = c
			} else {
				cs[s] = map[string]string{"error": err.Error()}
			}
		}
		env["containers"] = cs
	}
	env["stores"] = r.storeSettings(ctx)
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.dir, "environment.json"), b, 0o644)
}

func (r *specRun) dockerInfo(ctx context.Context) any {
	out, err := docker(ctx, "info", "--format", "{{json .}}")
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	var info struct {
		ServerVersion, OperatingSystem, KernelVersion string
		MemTotal                                      int64
		NCPU                                          int
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return map[string]string{"error": err.Error()}
	}
	return map[string]any{"server_version": info.ServerVersion, "os": info.OperatingSystem,
		"kernel": info.KernelVersion, "mem_total": info.MemTotal, "ncpu": info.NCPU}
}

func (r *specRun) inspectContainer(ctx context.Context, service string) (containerEnv, error) {
	out, err := docker(ctx, "inspect", r.container(service))
	if err != nil {
		return containerEnv{}, err
	}
	return parseInspect(out)
}

// parseInspect reads the recorded fields of `docker inspect` output, keeping only memory settings from the environment.
func parseInspect(out string) (containerEnv, error) {
	var list []struct {
		Image  string
		Config struct {
			Image string
			Cmd   []string
			Env   []string
		}
		HostConfig struct {
			Memory   int64
			NanoCpus int64
		}
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return containerEnv{}, err
	}
	if len(list) != 1 {
		return containerEnv{}, fmt.Errorf("docker inspect: %d containers", len(list))
	}
	c := list[0]
	e := containerEnv{Image: c.Config.Image, ImageID: c.Image, MemoryLimit: c.HostConfig.Memory,
		NanoCPUs: c.HostConfig.NanoCpus, Cmd: c.Config.Cmd, Env: []string{}}
	for _, v := range c.Config.Env {
		for _, p := range envPrefixes {
			if strings.HasPrefix(v, p) {
				e.Env = append(e.Env, v)
				break
			}
		}
	}
	return e, nil
}

// storeSettings asks each connected store for its version and memory settings.
func (r *specRun) storeSettings(ctx context.Context) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out := map[string]any{}
	record := func(name string, f func() (map[string]any, error)) {
		m, err := f()
		if err != nil {
			m = map[string]any{"error": err.Error()}
		}
		out[name] = m
	}
	if d, ok := r.reg.Neo4j(); ok {
		record("neo4j", func() (map[string]any, error) {
			sess := d.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeRead})
			defer sess.Close(context.WithoutCancel(ctx))
			m := map[string]any{}
			res, err := sess.Run(ctx, "CALL dbms.components() YIELD versions, edition RETURN versions[0] AS v, edition", nil)
			if err != nil {
				return nil, err
			}
			if rec, err := res.Single(ctx); err == nil {
				m["version"], _ = rec.Get("v")
				m["edition"], _ = rec.Get("edition")
			}
			res, err = sess.Run(ctx, "SHOW SETTINGS YIELD name, value WHERE name STARTS WITH 'server.memory' OR "+
				"name STARTS WITH 'db.memory' OR name STARTS WITH 'dbms.memory' RETURN name, value", nil)
			if err != nil {
				return m, nil
			}
			for res.Next(ctx) {
				n, _ := res.Record().Get("name")
				v, _ := res.Record().Get("value")
				if name, ok := n.(string); ok {
					m[name] = v
				}
			}
			return m, res.Err()
		})
	}
	if db, ok := r.reg.MySQL(); ok {
		record("mysql", func() (map[string]any, error) {
			var v string
			var pool int64
			err := db.QueryRowContext(ctx, "SELECT @@version, @@innodb_buffer_pool_size").Scan(&v, &pool)
			return map[string]any{"version": v, "innodb_buffer_pool_size": pool}, err
		})
	}
	if db, ok := r.reg.Mongo(); ok {
		record("mongo", func() (map[string]any, error) {
			var raw bson.Raw
			if err := db.RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Decode(&raw); err != nil {
				return nil, err
			}
			m := map[string]any{}
			if v, err := raw.LookupErr("version"); err == nil {
				m["version"] = v.StringValue()
			}
			if v, err := raw.LookupErr("wiredTiger", "cache", "maximum bytes configured"); err == nil {
				m["wiredtiger_cache_bytes"], _ = v.AsInt64OK()
			}
			return m, nil
		})
	}
	if db, ok := r.reg.ClickHouse(); ok {
		record("clickhouse", func() (map[string]any, error) {
			var v, mark string
			if err := db.QueryRowContext(ctx, "SELECT version()").Scan(&v); err != nil {
				return nil, err
			}
			m := map[string]any{"version": v}
			if db.QueryRowContext(ctx, "SELECT value FROM system.server_settings WHERE name = 'mark_cache_size'").Scan(&mark) == nil {
				m["mark_cache_size"] = mark
			}
			return m, nil
		})
	}
	if sess, ok := r.reg.Cassandra(); ok {
		record("cassandra", func() (map[string]any, error) {
			var v string
			err := sess.Query("SELECT release_version FROM system.local").WithContext(ctx).Scan(&v)
			return map[string]any{"version": v}, err
		})
	}
	return out
}

// copyRecord writes the record mapping and its statistics as they are now to the result folder (suffix "" at the
// start, "_end" after the runs when the copies changed the record), so a result keeps which store held which column.
func (r *specRun) copyRecord(suffix string) {
	src := r.cfg.MappingPath()
	b, err := os.ReadFile(src)
	if err != nil {
		fmt.Printf("record mapping: %v\n", err)
		return
	}
	if suffix != "" {
		if start, err := os.ReadFile(filepath.Join(r.dir, "record_mapping.json")); err == nil && string(start) == string(b) {
			return
		}
	}
	_ = os.WriteFile(filepath.Join(r.dir, "record_mapping"+suffix+".json"), b, 0o644)
	if st, err := os.ReadFile(stats.PathFor(src)); err == nil {
		_ = os.WriteFile(filepath.Join(r.dir, "record_stats"+suffix+".json"), st, 0o644)
	}
}
