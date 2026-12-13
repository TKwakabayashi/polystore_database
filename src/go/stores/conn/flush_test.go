package conn

import (
	"context"
	"fmt"
	"testing"
)

// TestLevelDBFlush checks that reads after a bulk write come from memory until Flush, and from table files after.
func TestLevelDBFlush(t *testing.T) {
	ctx := context.Background()
	s, err := openLevelDB(ctx, t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)
	b := &KVBatch{}
	for i := range 2000 {
		b.Put([]byte(fmt.Sprintf("P\x00%06d", i)), make([]byte, 64))
	}
	if err := s.Write(b); err != nil {
		t.Fatal(err)
	}
	read := func() int64 {
		before, _ := s.ReadCounters()
		for i := 0; i < 2000; i += 10 {
			if _, ok, err := s.Get([]byte(fmt.Sprintf("P\x00%06d", i))); err != nil || !ok {
				t.Fatalf("get %d: %v %v", i, ok, err)
			}
		}
		after, _ := s.ReadCounters()
		return after["read_bytes"] - before["read_bytes"]
	}
	if n := read(); n != 0 {
		t.Errorf("before Flush, %d bytes were read from files; want 0 (the memtable)", n)
	}
	if err := s.Flush([][]byte{[]byte("P\x00")}); err != nil {
		t.Fatal(err)
	}
	if n := read(); n == 0 {
		t.Error("after Flush, no bytes were read from files")
	}
}
