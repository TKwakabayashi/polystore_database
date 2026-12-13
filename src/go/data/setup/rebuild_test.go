package setup

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"polystore_database/src/go/catalog"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// TestRebuildScript checks the script for the template record with Person.firstName and the relationship
// property KNOWS.creationDate moved off Neo4j, and Place.name moved while Tag.name stays.
func TestRebuildScript(t *testing.T) {
	md, err := catalog.LoadMappingDictionary("../../../../datastore/datasets/ldbc_snb_sf1/mapping.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		obj         catalog.ObjectType
		label, prop string
	}{{catalog.ObjEntity, "Person", "firstName"}, {catalog.ObjEntity, "Place", "name"}, {catalog.ObjRelationship, "KNOWS", "creationDate"}} {
		if md, err = md.Placed(m.obj, m.label, []string{m.prop}, "leveldb"); err != nil {
			t.Fatal(err)
		}
	}
	got, err := RebuildScript(md, RebuildOptions{Container: "polystore-ldbc_sf1-neo4j-1", Mapping: "mapping.json",
		Now: time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "rebuild.golden.sh")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("script differs from %s (go test ./data/setup/ -update)", path)
	}
	md.UUIDStorage = "binary"
	if _, err := RebuildScript(md, RebuildOptions{}); err == nil {
		t.Error("a binary uuid store must be refused")
	}
}
