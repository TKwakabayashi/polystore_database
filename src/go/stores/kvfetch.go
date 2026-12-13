package stores

import (
	"context"
	"fmt"
)

// KVFetch is how a key-value store reads the values of one query. The executor sets it on the context
// (ExecOptions), so the stores do not depend on settings.
type KVFetch struct {
	// BatchKeys is the number of ids read per batch: their keys go in one MultiGet when the store has one
	// (RocksDB). 0 or 1 reads key by key.
	BatchKeys int
	// Parallelism is the number of batches read at once inside one query (1 = serial).
	Parallelism int
	// Index is how a scan with an indexable condition finds its entities.
	Index KVIndex
}

// KVIndex is how a key-value store uses its reverse index for a scan whose condition it can answer
// (KVSQuery.PrimaryEq / PrimaryRange). The condition is still applied to the values, so every mode gives the
// same rows.
type KVIndex string

const (
	// KVIndexSeek reads only the range of the reverse index that matches (the default; "" means this too).
	KVIndexSeek KVIndex = "seek"
	// KVIndexScan reads the whole reverse index of the condition's property: one key per entity, like a table
	// scan without an index.
	KVIndexScan KVIndex = "scan"
	// KVIndexOff ignores the index and reads every entity key of the label (one key per property).
	KVIndexOff KVIndex = "off"
)

// ParseKVIndex checks a KVIndex name ("" is seek).
func ParseKVIndex(s string) (KVIndex, error) {
	switch m := KVIndex(s); m {
	case "", KVIndexSeek:
		return KVIndexSeek, nil
	case KVIndexScan, KVIndexOff:
		return m, nil
	}
	return "", fmt.Errorf("unknown kv index mode %q (seek / scan / off)", s)
}

type kvFetchKey struct{}

// WithKVFetch returns ctx carrying f.
func WithKVFetch(ctx context.Context, f KVFetch) context.Context {
	return context.WithValue(ctx, kvFetchKey{}, f)
}

// KVFetchFrom returns the options on ctx (zero value: key by key, serial).
func KVFetchFrom(ctx context.Context) KVFetch {
	f, _ := ctx.Value(kvFetchKey{}).(KVFetch)
	return f
}
