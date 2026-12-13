package runner

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

// canonRows makes a row multiset comparable as a string (floats to 10 significant digits).
func canonRows(rows []map[string]any) string { return strings.Join(canonRowList(rows), "\n") }

// canonRowList is canonRows' rows, sorted.
func canonRowList(rows []map[string]any) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		keys := make([]string, 0, len(row))
		for k := range row {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			v := row[k]
			switch x := v.(type) {
			case float64:
				v = fmt.Sprintf("%.10g", x) // the order of an avg changes the last digits
			case neo4j.Date:
				v = x.Time().UTC().Format(time.RFC3339Nano) // the executor holds dates as UTC midnight
			case time.Time:
				v = x.UTC().Format(time.RFC3339Nano) // Neo4j and the executor write zones differently
			}
			fmt.Fprintf(&b, "%s=%v;", k, v)
		}
		out[i] = b.String()
	}
	sort.Strings(out)
	return out
}

// compareRows compares result rows with the expected ones: match is "true" when the multisets are equal, "subset"
// when every result row is expected (fewer rows), else "false"; recall is the share of expected rows found
// (empty without the expected rows). want is the hash of the expected rows, exp the rows (canonRowList) or nil.
func compareRows(rows []map[string]any, want string, exp []string) (match, recall string) {
	got := canonRowList(rows)
	if rowsHash(rows) == want {
		if exp != nil {
			return "true", "1"
		}
		return "true", ""
	}
	if exp == nil {
		return "false", ""
	}
	left := map[string]int{}
	for _, r := range exp {
		left[r]++
	}
	found := 0
	for _, r := range got {
		if left[r] > 0 {
			left[r]--
			found++
		}
	}
	match = "false"
	if found == len(got) {
		match = "subset"
	}
	if len(exp) == 0 {
		return match, ""
	}
	return match, strconv.FormatFloat(float64(found)/float64(len(exp)), 'f', 4, 64)
}
