package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// oracleEntry is the expected result of one workload / query version / case. Verify writes the entries to
// oracle.json; OracleFrom reads them back, so a store where Neo4j no longer holds every property (after a
// move or a rebuild) is still checked against the result of the full store.
type oracleEntry struct {
	Workload string            `json:"workload"`
	Query    string            `json:"query"`
	Case     string            `json:"case"`
	Cypher   string            `json:"cypher"` // the workload's Cypher (not neo4j_cypher); checked on load
	Params   map[string]string `json:"params"` // checked on load
	Rows     int               `json:"rows"`
	Hash     string            `json:"sha256"` // of canonRows
	// Canon are the rows (canonRowList) when the spec sets oracle_rows, for recall and subset matching.
	Canon []string `json:"canon,omitempty"`
}

func oracleKey(w, q, c string) string { return w + "/" + q + "/" + c }

// rowsHash is the hash of the canonical rows (oracle.json keeps it instead of the rows).
func rowsHash(rows []map[string]any) string {
	h := sha256.Sum256([]byte(canonRows(rows)))
	return hex.EncodeToString(h[:])
}

func loadOracle(path string) (map[string]oracleEntry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("oracle: %w", err)
	}
	var list []oracleEntry
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("oracle %s: %w", path, err)
	}
	out := make(map[string]oracleEntry, len(list))
	for _, e := range list {
		out[oracleKey(e.Workload, e.Query, e.Case)] = e
	}
	return out, nil
}

// writeOracle rewrites dir/oracle.json with the entries (sorted by key).
func writeOracle(dir string, es map[string]oracleEntry) error {
	keys := slices.Sorted(maps.Keys(es))
	list := make([]oracleEntry, len(keys))
	for i, k := range keys {
		list[i] = es[k]
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "oracle.json"), b, 0o644)
}

// useOracle takes the expected rows of the current workload / query / case from the loaded oracle. An entry
// taken with other Cypher or parameters is not used (the condition then has no match).
func (r *specRun) useOracle(cypher string) {
	e, ok := r.loaded[oracleKey(r.wname, r.qv, r.label)]
	switch {
	case !ok:
		fmt.Printf("[%s/%s/%s] not in the oracle, no match\n", r.wname, r.qv, r.label)
	case e.Cypher != cypher || !maps.Equal(e.Params, r.params):
		fmt.Printf("[%s/%s/%s] the oracle ran other Cypher or parameters, no match\n", r.wname, r.qv, r.label)
	default:
		r.oracle[r.qv+"/"+r.label] = e.Hash
		if e.Canon != nil {
			r.expected[r.qv+"/"+r.label] = e.Canon
		}
	}
}
