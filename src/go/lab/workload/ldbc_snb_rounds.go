package workload

import (
	"polystore_database/src/go/catalog"
	"polystore_database/src/go/data/migrate"
	"polystore_database/src/go/query/physical"
)

// Round workloads (custom, ldbc_snb): KNOWS traversals run in rounds of k hops (path_preds rounds) with conditions
// at the round boundaries. A: element conditions in the Cypher; B / C: rules and D: frontier operations in the
// rounds configuration (roundsConfigs), which a spec tuning may replace. Neo4j cannot run the rules from the
// workload's Cypher, so a workload with rules has <name>.oracle.cypher (the same query with the rules written in
// Cypher), which verify runs instead. The *1..4 versions can be checked against Neo4j; the unbounded ones (L) are
// for long traversals and are checked by giving the same answer for every k.
//
// The Person columns (gender, birthday) and KNOWS.creationDate move to the placement's store, so the conditions
// and rules read values outside Neo4j. Person 14 (male, 19 friends) reaches 9,365 people within 3 hops in sf1;
// Neo4j enumerates its *1..4 paths in about a minute (the RB1 oracle took 48 s).

// roundsConfigs are the default rounds configurations of the round workloads. One hop per round merges partial paths
// at every node: on the sf1 KNOWS graph a 2-hop round from the second frontier (hundreds of people) returns millions
// of paths (RB1 took 3.9 s with k = 1 and 120 s with k = 2). The two-sided search keeps small frontiers, so k = 2.
var roundsConfigs = map[string]*physical.RoundsConfig{
	"RA1":  {K: 1},
	"RA1L": {K: 1},
	"RB1":  {K: 1, Rules: []physical.RuleSpec{monotoneDates}},
	"RB1L": {K: 1, Rules: []physical.RuleSpec{monotoneDates}},
	"RB2":  {K: 1, Rules: []physical.RuleSpec{{Kind: "count", Prop: "gender", Op: "=", Value: "male", Max: 1}}},
	"RC1":  {K: 1, Rules: []physical.RuleSpec{{Kind: "simple"}}},
	"RD1":  {K: 1, Frontier: []physical.FrontierSpec{{Kind: "top_n", N: 20, Prop: "birthday", Order: "desc"}}},
	"RBI1": {K: 2, Output: "distance", Bidirectional: true},
}

// monotoneDates: the KNOWS relationships of a path were created in increasing order.
var monotoneDates = physical.RuleSpec{Kind: "monotone", Part: "rels", Prop: "creationDate", Order: "asc", Strict: true}

var roundsStart = map[string]string{"personId": "14", "gender": "male"}

func roundsMigrations(mode migrate.MigrationMode, isMigration bool) []migrate.MigrationConfig {
	if !isMigration {
		return nil
	}
	return []migrate.MigrationConfig{
		{ObjType: catalog.ObjEntity, Entity: "Person", Properties: []string{"gender", "birthday"}, Mode: mode},
		{ObjType: catalog.ObjRelationship, Entity: "KNOWS", Properties: []string{"creationDate"}, Mode: mode},
	}
}

func roundsWorkload(name string, params map[string]string) workloadDef {
	return func(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
		p := map[string]string{}
		for k, v := range params {
			p[k] = v
		}
		return query("ldbc_snb", name), p, roundsMigrations(mode, isMigration)
	}
}

// RA1 / RA1L: every node of the path has the given gender (A only; *1..4 / unbounded).
var DefineWorkloadRA1 = roundsWorkload("RA1", roundsStart)
var DefineWorkloadRA1L = roundsWorkload("RA1L", roundsStart)

// RB1 / RB1L: KNOWS created in increasing order along the path (B monotone; *1..4 / unbounded).
var DefineWorkloadRB1 = roundsWorkload("RB1", map[string]string{"personId": "14"})
var DefineWorkloadRB1L = roundsWorkload("RB1L", map[string]string{"personId": "14"})

// RB2: at most one node of the given gender on the path, the start and the end included (B count).
var DefineWorkloadRB2 = roundsWorkload("RB2", roundsStart)

// RC1: no node repeated on the path (C simple: partial paths do not merge).
var DefineWorkloadRC1 = roundsWorkload("RC1", map[string]string{"personId": "14"})

// RD1: nodes born since a date, keeping the 20 youngest frontier nodes after each hop (D top_n: approximate; the
// exact answer is 7,505 people in sf1).
var DefineWorkloadRD1 = roundsWorkload("RD1", map[string]string{"personId": "14", "since": "1982-01-01"})

// RBI1: the shortest path between two people through people of the given gender, searched from both ends (14 and
// 440 are 4 hops apart through men in sf1).
var DefineWorkloadRBI1 = roundsWorkload("RBI1", map[string]string{"personId": "14", "otherId": "440", "gender": "male"})
