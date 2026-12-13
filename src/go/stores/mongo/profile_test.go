package mongo

import (
	"encoding/json"
	"testing"
	"time"
)

func TestExplainPhases(t *testing.T) {
	var doc map[string]any
	js := `{"stages":[{"$cursor":{"executionStats":{"executionStages":{"stage":"FETCH","nReturned":5,
		"executionTimeMillisEstimate":3,"docsExamined":5,"inputStage":{"stage":"IXSCAN","nReturned":5,
		"executionTimeMillisEstimate":1,"keysExamined":6}}}}},
		{"$project":{},"nReturned":5,"executionTimeMillisEstimate":4}]}`
	if err := json.Unmarshal([]byte(js), &doc); err != nil {
		t.Fatal(err)
	}
	got := explainPhases(doc)
	if len(got) != 3 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Name != "FETCH" || got[0].Time != 3*time.Millisecond || got[0].Hits != 5 {
		t.Errorf("fetch: %+v", got[0])
	}
	if got[1].Name != "IXSCAN" || got[1].Depth != 1 || got[1].Hits != 6 {
		t.Errorf("ixscan: %+v", got[1])
	}
	if got[2].Name != "$project" || got[2].Time != 4*time.Millisecond {
		t.Errorf("project: %+v", got[2])
	}
}
