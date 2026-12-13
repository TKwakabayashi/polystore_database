package eval

import (
	"testing"
	"time"

	"polystore_database/src/go/query/ir"
	"polystore_database/src/go/stores"
)

// ParseDateString returns the same as trying the three layouts in order.
func TestParseDateStringMatchesLayouts(t *testing.T) {
	old := func(s string) (time.Time, bool) {
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02"} {
			if tm, err := time.Parse(layout, s); err == nil {
				return tm.UTC(), true
			}
		}
		return time.Time{}, false
	}
	for _, s := range []string{
		"2012-02-22 14:05:58.785000", "2012-02-22 14:05:58", "2012-02-22", "2012-02-22T14:05:58.785Z",
		"2012-02-22T14:05:58+09:00", "1985-01-01", "not a date", "", "2012-02-22X",
	} {
		g, gok := ParseDateString(s)
		w, wok := old(s)
		if gok != wok || !g.Equal(w) {
			t.Errorf("%q: got %v,%v want %v,%v", s, g, gok, w, wok)
		}
	}
}

// Values typed bytes stay []byte, so size() counts bytes, not runes.
func TestDecodeBytesSize(t *testing.T) {
	raw := []byte("\xe3\x81\x82\xff\x00") // one 3-byte rune, an invalid byte, a NUL
	for _, in := range []any{raw, string(raw)} {
		v := Decode(in, stores.KindValue, "bytes")
		if b, ok := v.([]byte); !ok || string(b) != string(raw) {
			t.Fatalf("Decode(%T) = %T %v", in, v, v)
		}
		n, err := Eval(&ir.Call{Fn: "size", Args: []ir.Expr{&ir.Column{Key: "i.data"}}}, Row{"i.data": v})
		if err != nil || n != int64(5) {
			t.Errorf("size = %v %v, want 5", n, err)
		}
	}
}
