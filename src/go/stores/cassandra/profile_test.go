package cassandra

import (
	"testing"
	"time"
)

func TestTraceFold(t *testing.T) {
	ev := func(act, th string, el int) map[string]any {
		return map[string]any{"activity": act, "thread": th, "source_elapsed": el}
	}
	got := traceFold([]map[string]any{
		ev("Executing single-partition query on Person", "R-1", 100),
		ev("Read 1 live rows and 0 tombstone cells", "R-1", 400),
		ev("Executing single-partition query on Person", "R-2", 150),
		ev("Read 3 live rows and 0 tombstone cells", "R-2", 250),
	})
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Rows != 2 || got[0].Time != 0 {
		t.Errorf("query phase: %+v", got[0])
	}
	if got[1].Name != "Read # live rows and # tombstone cells" || got[1].Rows != 2 || got[1].Time != 400*time.Microsecond {
		t.Errorf("read phase: %+v", got[1])
	}
}
