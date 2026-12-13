package setup

// rebuild.go: a script that rebuilds the Neo4j store with only the columns the record keeps in Neo4j (and uuid).
// Deleting moved columns leaves their records' space in the store files; Neo4j Community has no in-place
// compaction (neo4j-admin database copy is Enterprise), so the script exports CSV with APOC and imports it into a
// new store with neo4j-admin database import full. Experiments compare such a store with one where the columns
// were only deleted.

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"polystore_database/src/go/catalog"
)

// RebuildOptions name what the script works on.
type RebuildOptions struct {
	Container string // the Neo4j container (compose: <project>-neo4j-1)
	Database  string // the database to replace (default neo4j)
	Mapping   string // the record the script was made from (for its header)
	Now       time.Time
}

// importColumn is one CSV column: its header (name and neo4j-admin import type), the Cypher that writes it, and
// the statements that restore its empty strings after the import.
type importColumn struct {
	header, expr string
	fix          []string
}

// emptySentinel stands for an empty string in the CSV. Fields are quoted only when needed, so a null and an empty
// string would both be empty fields, which the import skips; the export writes empty strings as this value and the
// schema step sets them back to "".
const emptySentinel = "__polystore_empty_string__"

// importType returns the import header suffix of a mapping type and how a value v is written to CSV.
func importType(t string, v string) (string, string, error) {
	switch t {
	case "string":
		return "", "CASE WHEN " + v + " = '' THEN '" + emptySentinel + "' ELSE " + v + " END", nil
	case "int", "long", "double", "float", "boolean":
		return ":" + t, v, nil
	case "date", "datetime":
		return ":" + t, "toString(" + v + ")", nil
	case "list<string>":
		return ":string[]", "apoc.text.join(" + v + ", ';')", nil
	case "list<long>", "list<int>":
		return ":long[]", "apoc.text.join([x IN " + v + " | toString(x)], ';')", nil
	}
	return "", "", fmt.Errorf("type %q has no import header", t)
}

func quoteName(n string) string { return "`" + strings.ReplaceAll(n, "`", "``") + "`" }

// nodeColumns returns the kept node properties as columns. A property that some labels keep and others moved is
// written only for the labels that keep it.
func nodeColumns(md *catalog.MappingDictionary) ([]importColumn, error) {
	type use struct {
		keep, move []string
		typ        string
	}
	props := map[string]*use{}
	for label, e := range md.Entities {
		for p, pm := range e.Properties {
			if p == "uuid" || pm == nil {
				continue
			}
			u := props[p]
			if u == nil {
				u = &use{}
				props[p] = u
			}
			if !md.CheckDatastore(catalog.ObjEntity, label, []string{p}, "neo4j") {
				u.move = append(u.move, label)
				continue
			}
			if u.typ != "" && u.typ != pm.Type {
				return nil, fmt.Errorf("node property %s is %s and %s", p, u.typ, pm.Type)
			}
			u.typ = pm.Type
			u.keep = append(u.keep, label)
		}
	}
	names := make([]string, 0, len(props))
	for p := range props {
		names = append(names, p)
	}
	sort.Strings(names)
	var out []importColumn
	for _, p := range names {
		u := props[p]
		if len(u.keep) == 0 {
			continue
		}
		v := "n." + quoteName(p)
		if len(u.move) > 0 {
			sort.Strings(u.keep)
			conds := make([]string, len(u.keep))
			for i, l := range u.keep {
				conds[i] = "n:" + quoteName(l)
			}
			v = "CASE WHEN " + strings.Join(conds, " OR ") + " THEN " + v + " END"
		}
		suffix, expr, err := importType(u.typ, v)
		if err != nil {
			return nil, fmt.Errorf("node property %s: %w", p, err)
		}
		c := importColumn{header: p + suffix, expr: expr}
		if u.typ == "string" {
			sort.Strings(u.keep)
			for _, l := range u.keep {
				c.fix = append(c.fix, fmt.Sprintf("MATCH (n:%s) WHERE n.%s = '%s' CALL { WITH n SET n.%s = '' } IN TRANSACTIONS OF 10000 ROWS;",
					quoteName(l), quoteName(p), emptySentinel, quoteName(p)))
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// relColumns returns the kept properties of a relationship type.
func relColumns(md *catalog.MappingDictionary, typ string) ([]importColumn, error) {
	var out []importColumn
	r := md.Relationships[typ]
	names := make([]string, 0, len(r.Properties))
	for p := range r.Properties {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		if p == "uuid" || !md.CheckDatastore(catalog.ObjRelationship, typ, []string{p}, "neo4j") {
			continue
		}
		suffix, expr, err := importType(r.Properties[p].Type, "r."+quoteName(p))
		if err != nil {
			return nil, fmt.Errorf("relationship %s.%s: %w", typ, p, err)
		}
		c := importColumn{header: p + suffix, expr: expr}
		if r.Properties[p].Type == "string" {
			c.fix = []string{fmt.Sprintf("MATCH ()-[r:%s]->() WHERE r.%s = '%s' CALL { WITH r SET r.%s = '' } IN TRANSACTIONS OF 10000 ROWS;",
				quoteName(typ), quoteName(p), emptySentinel, quoteName(p))}
		}
		out = append(out, c)
	}
	return out, nil
}

func returnList(fixed []string, cols []importColumn) string {
	parts := append([]string{}, fixed...)
	for _, c := range cols {
		parts = append(parts, c.expr+" AS "+quoteName(c.header))
	}
	return strings.Join(parts, ", ")
}

// RebuildScript returns the rebuild script for md. It fails when the record keeps uuids as bytes (the CSV carries
// text) or a kept property has two types or a type the import cannot read.
func RebuildScript(md *catalog.MappingDictionary, o RebuildOptions) (string, error) {
	if md.UUIDStorage == "binary" {
		return "", fmt.Errorf("the record keeps uuids as bytes; rebuild from a text store (admin uuid-format -format text)")
	}
	if o.Database == "" {
		o.Database = "neo4j"
	}
	nodes, err := nodeColumns(md)
	if err != nil {
		return "", err
	}
	types := make([]string, 0, len(md.Relationships))
	for t := range md.Relationships {
		types = append(types, t)
	}
	sort.Strings(types)

	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	w("#!/usr/bin/env bash\n")
	w("# Rebuilds the Neo4j store with only the columns the record keeps in Neo4j, and uuid.\n")
	w("# Generated by `admin neo4j-rebuild` on %s from %s.\n", o.Now.Format("2006-01-02 15:04"), o.Mapping)
	w("#\n")
	w("# This replaces database %s. Run the steps in order:\n", o.Database)
	w("#   ./rebuild.sh dump     # stop Neo4j and write %s.dump here (the way back); start it again\n", o.Database)
	w("#   ./rebuild.sh export   # CSV of the kept columns to the import volume (Neo4j started with NEO4J_APOC_EXPORT=true)\n")
	w("#   ./rebuild.sh import   # stop Neo4j, neo4j-admin database import full, start it\n")
	w("#   ./rebuild.sh schema   # constraints and indexes saved by export\n")
	w("#   ./rebuild.sh check    # node and relationship counts against those saved by export\n")
	w("#   ./rebuild.sh restore  # the way back: stop Neo4j, load %s.dump from here, start it\n", o.Database)
	w("# NEO4J_PASSWORD must be set. Lists are written with ';' between elements (import's default delimiter).\n")
	w("# Fields are quoted only when needed, so a null is an empty field, which the import skips. Empty strings are\n")
	w("# written as %s and set back to \"\" by the schema step (empty elements inside lists are not kept).\n", emptySentinel)
	w("set -euo pipefail\n")
	w("cd \"$(dirname \"$0\")\"\n")
	w("C=${NEO4J_CONTAINER:-%s}\n", o.Container)
	w("DB=%s\n", o.Database)
	w("PW=${NEO4J_PASSWORD:?set NEO4J_PASSWORD}\n")
	w("cyp() { docker exec -i \"$C\" cypher-shell -u neo4j -p \"$PW\" --format plain \"$@\"; }\n")
	w("vol() { docker inspect -f \"{{range .Mounts}}{{if eq .Destination \\\"$1\\\"}}{{.Name}}{{end}}{{end}}\" \"$C\"; }\n")
	w("wait_up() { for _ in $(seq 1 120); do cyp \"RETURN 1\" >/dev/null 2>&1 && return 0; sleep 2; done; echo \"neo4j did not start\" >&2; return 1; }\n")
	w("counts() { cyp \"MATCH (n) WITH count(n) AS n MATCH ()-[r]->() RETURN n, count(r) AS r\" | tail -n 1; }\n\n")

	w("do_dump() {\n")
	w("  docker stop \"$C\"\n")
	w("  docker run --rm -v \"$(vol /data)\":/data -v \"$PWD\":/dumps \"$(docker inspect -f '{{.Config.Image}}' \"$C\")\" \\\n")
	w("    neo4j-admin database dump \"$DB\" --to-path=/dumps --overwrite-destination\n")
	w("  docker start \"$C\" && wait_up\n")
	w("}\n\n")

	w("do_export() {\n")
	w("  # Every relationship type must be in the record, or its relationships would be lost.\n")
	w("  known=\"%s\"\n", strings.Join(types, " "))
	w("  for t in $(cyp \"CALL db.relationshipTypes() YIELD relationshipType RETURN relationshipType\" | tail -n +2 | tr -d '\"'); do\n")
	w("    case \" $known \" in *\" $t \"*) ;; *) echo \"relationship type $t is not in the record\" >&2; exit 1 ;; esac\n")
	w("  done\n")
	w("  unq() { tail -n +2 | sed -e 's/^\"//' -e 's/\"$//' -e 's/\\\\\"/\"/g' -e 's/$/;/'; }\n")
	w("  { cyp \"SHOW CONSTRAINTS YIELD createStatement RETURN createStatement\" | unq\n")
	w("    cyp \"SHOW INDEXES YIELD type, owningConstraint, createStatement WHERE type <> 'LOOKUP' AND owningConstraint IS NULL RETURN createStatement\" | unq\n")
	w("  } > rebuild_schema.cypher\n")
	w("  counts > rebuild_counts.txt\n")
	w("  cyp <<'CYPHER'\n")
	w("CALL apoc.export.csv.query(\"MATCH (n) RETURN %s\", \"rebuild_nodes.csv\", {quotes: 'ifNeeded'}) YIELD file RETURN file;\n",
		returnList([]string{"id(n) AS `:ID`", "apoc.text.join(labels(n), ';') AS `:LABEL`", "n.uuid AS uuid"}, nodes))
	var relArgs, fixes []string
	for _, c := range nodes {
		fixes = append(fixes, c.fix...)
	}
	for _, t := range types {
		cols, err := relColumns(md, t)
		if err != nil {
			return "", err
		}
		for _, c := range cols {
			fixes = append(fixes, c.fix...)
		}
		file := "rebuild_rels_" + strings.ToLower(t) + ".csv"
		relArgs = append(relArgs, "--relationships=/import/"+file)
		w("CALL apoc.export.csv.query(\"MATCH (a)-[r:%s]->(b) RETURN %s\", \"%s\", {quotes: 'ifNeeded'}) YIELD file RETURN file;\n",
			quoteName(t), returnList([]string{"id(a) AS `:START_ID`", "id(b) AS `:END_ID`", "'" + t + "' AS `:TYPE`", "r.uuid AS uuid"}, cols), file)
	}
	w("CYPHER\n")
	w("}\n\n")

	w("do_import() {\n")
	w("  img=$(docker inspect -f '{{.Config.Image}}' \"$C\"); data=$(vol /data); imp=$(vol /var/lib/neo4j/import)\n")
	w("  docker stop \"$C\"\n")
	w("  docker run --rm -v \"$data\":/data -v \"$imp\":/import:ro \"$img\" neo4j-admin database import full \"$DB\" \\\n")
	w("    --nodes=/import/rebuild_nodes.csv \\\n")
	for _, a := range relArgs {
		w("    %s \\\n", a)
	}
	w("    --multiline-fields=true --overwrite-destination=true\n")
	w("  docker start \"$C\" && wait_up\n")
	w("}\n\n")

	w("do_restore() {\n")
	w("  docker stop \"$C\"\n")
	w("  docker run --rm -v \"$(vol /data)\":/data -v \"$PWD\":/dumps \"$(docker inspect -f '{{.Config.Image}}' \"$C\")\" \\\n")
	w("    neo4j-admin database load \"$DB\" --from-path=/dumps --overwrite-destination\n")
	w("  docker start \"$C\" && wait_up\n")
	w("}\n\n")
	w("do_schema() {\n")
	w("  cyp < rebuild_schema.cypher\n")
	if len(fixes) > 0 {
		w("  # empty strings back from %s\n", emptySentinel)
		w("  cyp <<'CYPHER'\n")
		for _, f := range fixes {
			w("%s\n", f)
		}
		w("CYPHER\n")
	}
	w("}\n\n")
	w("do_check() {\n")
	w("  want=$(cat rebuild_counts.txt); got=$(counts)\n")
	w("  [ \"$want\" = \"$got\" ] && echo \"counts match: $got\" || { echo \"counts differ: want $want, got $got\" >&2; exit 1; }\n")
	w("}\n\n")
	w("case \"${1:-}\" in\n")
	w("  dump) do_dump ;;\n  export) do_export ;;\n  import) do_import ;;\n  schema) do_schema ;;\n  check) do_check ;;\n  restore) do_restore ;;\n")
	w("  *) echo \"usage: $0 {dump|export|import|schema|check|restore}\" >&2; exit 1 ;;\n")
	w("esac\n")
	return b.String(), nil
}
