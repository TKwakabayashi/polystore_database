// Command admin maintains a store instance: setup, migration, statistics and uuid format.
//
//	admin setup [-dataset NAME]   rebuild datastore/runtime/ for the running dataset
//	admin migrate -workload NAME -migmode a_to_b   (or -spec FILE: the spec's migrate list)
//	admin flush                   write the key-value stores' memtables to their files
//	admin neo4j-rebuild -out DIR  write DIR/rebuild.sh: rebuild Neo4j with only the columns the record keeps there
//	admin consolidate [-exclude Label.prop,TYPE.prop] [-delete]
//	admin stats
//	admin uuid-format -format text|binary
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"polystore_database/src/go/base/id"
	"polystore_database/src/go/base/kind"
	"polystore_database/src/go/catalog"
	"polystore_database/src/go/internal/paths"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"polystore_database/src/go/catalog/stats"
	"polystore_database/src/go/data/migrate"
	"polystore_database/src/go/data/setup"
	"polystore_database/src/go/lab/runner"
	workloads "polystore_database/src/go/lab/workload"
	"polystore_database/src/go/settings"
	"polystore_database/src/go/stores/conn"
)

func usage() {
	fmt.Fprintln(os.Stderr, "usage: admin <setup|migrate|flush|neo4j-rebuild|consolidate|stats|uuid-format> [flags]")
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	configPath := fs.String("config", "../../config/config.json", "config file (JSON)")
	dataset := fs.String("dataset", "", "setup: dataset folder in datastore/datasets (default: the config's dataset)")
	workload := fs.String("workload", "IC11", "migrate: workload whose migration configs are used")
	migMode := fs.String("migmode", "graph_to_rdb", "migrate: direction a_to_b")
	specPath := fs.String("spec", "", "migrate: take the properties from this lab spec's migrate list instead of -workload")
	outDir := fs.String("out", ".", "neo4j-rebuild: directory for rebuild.sh")
	container := fs.String("container", "", "neo4j-rebuild: the Neo4j container (default polystore-<dataset>-neo4j-1)")
	database := fs.String("db", "neo4j", "neo4j-rebuild: the database to rebuild")
	format := fs.String("format", "", "uuid-format: target uuid storage, text or binary")
	exclude := fs.String("exclude", "", "consolidate: properties that keep their placement (Label.prop or TYPE.prop, comma separated)")
	deleteSource := fs.Bool("delete", false, "consolidate: delete the values from the other databases after copying them back")
	_ = fs.Parse(os.Args[2:])

	cfg, err := conn.LoadConfig(paths.Resolve(*configPath))
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	layout := cfg.Layout()
	ctx := context.Background()

	switch cmd {
	case "setup":
		// Rebuild runtime/ for the running dataset: the record from the dataset's template, uuids, the uuid
		// indexes and empty other stores.
		ds := *dataset
		if ds == "" {
			ds = cfg.Dataset
		}
		running, rerr := setup.RunningDataset(ctx, layout)
		switch {
		case ds == "" && rerr != nil:
			log.Fatalf("setup: no dataset in the config and %v", rerr)
		case ds == "":
			ds = running
		case rerr == nil && running != ds:
			log.Fatalf("setup: the dataset is %s but the running containers are %s", ds, running)
		}
		log.Printf("setting up %s", ds)
		if err := setup.PrepareRuntime(ctx, layout, cfg, ds); err != nil {
			log.Fatalf("runtime: %v", err)
		}
		if _, err := catalog.LoadRecord(cfg.MappingPath()); err != nil {
			log.Fatalf("record mapping: %v", err)
		}
		if err := setup.AssignUUIDs(ctx, cfg, layout.LeaseLedger(), ds); err != nil {
			log.Fatalf("assign uuids: %v", err)
		}
		if err := setup.RunDataset(ctx, cfg, ds); err != nil {
			log.Fatalf("setup: %v", err)
		}
	case "migrate":
		mode := migrate.MigrationMode(*migMode)
		var migs []migrate.MigrationConfig
		if *specPath != "" {
			s, err := runner.LoadSpec(*specPath)
			if err != nil {
				log.Fatalf("spec: %v", err)
			}
			if migs = s.Migrations(); len(migs) == 0 {
				log.Fatalf("spec %s has no migrate list", *specPath)
			}
		} else {
			def, _, ok := workloads.Lookup(*workload)
			if !ok {
				log.Fatalf("unknown workload %q (available: %s)", *workload, workloads.Available())
			}
			_, _, migs = def(mode, true)
		}
		for i := range migs {
			migs[i].Mode = mode
			migs[i].DeleteSource = settings.MigrationDeleteSource
		}
		res, err := migrate.Run(ctx, cfg, migs)
		if err != nil {
			log.Fatalf("migrate: %v", err)
		}
		runner.PrintMigration(res)
	case "flush":
		// After a migration the key-value stores hold the copy in their memtables; experiments read from files.
		kinds := []kind.Kind{kind.LevelDB}
		if conn.RocksDBAvailable {
			kinds = append(kinds, kind.RocksDB)
		}
		reg, err := conn.NewRegistryFor(ctx, cfg, kinds...)
		if err != nil {
			log.Fatalf("flush: %v", err)
		}
		defer reg.Close(ctx)
		for _, k := range kinds {
			kv, _ := reg.KV(k)
			if f, ok := kv.(conn.Flusher); ok {
				start := time.Now()
				if err := f.Flush(nil); err != nil {
					log.Fatalf("flush %s: %v", k, err)
				}
				log.Printf("%s flushed in %s", k, time.Since(start).Round(time.Millisecond))
			}
		}
		if cfg.Cassandra != nil {
			log.Printf("cassandra: docker exec <project>-cassandra-1 nodetool flush %s", cfg.Cassandra.Keyspace)
		}
	case "neo4j-rebuild":
		md, err := catalog.LoadRecord(cfg.MappingPath())
		if err != nil {
			log.Fatalf("record mapping: %v", err)
		}
		c := *container
		if c == "" {
			out, err := exec.CommandContext(ctx, "docker", "ps", "--filter", "label=com.docker.compose.service=neo4j",
				"--format", "{{.Names}}").Output()
			names := strings.Fields(string(out))
			if err != nil || len(names) != 1 {
				log.Fatalf("neo4j-rebuild: pass -container (running neo4j containers: %v, %v)", names, err)
			}
			c = names[0]
		}
		script, err := setup.RebuildScript(md, setup.RebuildOptions{Container: c, Database: *database,
			Mapping: cfg.MappingPath(), Now: time.Now()})
		if err != nil {
			log.Fatalf("neo4j-rebuild: %v", err)
		}
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			log.Fatal(err)
		}
		path := filepath.Join(*outDir, "rebuild.sh")
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			log.Fatal(err)
		}
		log.Printf("wrote %s (read it, then: ./rebuild.sh dump, export, import, schema, check)", path)
	case "consolidate":
		// Bring every property back to Neo4j except the excluded ones, and record it.
		var ex []string
		for _, e := range strings.Split(*exclude, ",") {
			if e = strings.TrimSpace(e); e != "" {
				ex = append(ex, e)
			}
		}
		plan, err := migrate.Consolidate(cfg, ex, *deleteSource)
		for _, m := range plan.Moves {
			log.Printf("moved %s %v (%s)", m.Entity, m.Properties, m.Mode)
		}
		if len(plan.Replicas) > 0 {
			log.Printf("record set to neo4j for replicas: %v", plan.Replicas)
		}
		if err != nil {
			log.Fatalf("consolidate: %v", err)
		}
		if len(plan.Moves) == 0 && len(plan.Replicas) == 0 {
			log.Printf("everything is already in neo4j")
		}
	case "stats":
		// Planner statistics from the Neo4j count store, saved next to mapping.json.
		driver, err := neo4j.NewDriverWithContext(cfg.Neo4j.URI, neo4j.BasicAuth(cfg.Neo4j.User, cfg.Neo4j.Password, ""))
		if err != nil {
			log.Fatalf("connect neo4j: %v", err)
		}
		defer driver.Close(ctx)
		st, err := setup.CollectStats(ctx, driver)
		if err != nil {
			log.Fatalf("collect stats: %v", err)
		}
		path := stats.PathFor(cfg.MappingPath())
		if err := st.Save(path); err != nil {
			log.Fatalf("save stats: %v", err)
		}
		log.Printf("stats saved to %s (%d nodes, %d labels, %d relationship types)", path, st.Nodes, len(st.Labels), len(st.RelTypes))
	case "uuid-format":
		// Rewrites every Neo4j uuid to the target storage and records it. The other stores must be
		// set up and migrated again.
		target, err := id.ParseStorage(*format)
		if err != nil || *format == "" {
			log.Fatalf("uuid-format: -format text|binary is required")
		}
		md, err := catalog.LoadRecord(cfg.MappingPath())
		if err != nil {
			log.Fatalf("record mapping: %v", err)
		}
		id.SetStorage(target)
		if err := setup.ConvertUUIDFormat(ctx, cfg); err != nil {
			log.Fatalf("uuid-format: %v", err)
		}
		md.UUIDStorage = target.String()
		if err := md.SaveMappingDictionary(cfg.MappingPath()); err != nil {
			log.Fatalf("record mapping: %v", err)
		}
	default:
		usage()
	}
}
