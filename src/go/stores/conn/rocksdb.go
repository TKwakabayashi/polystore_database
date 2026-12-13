//go:build rocksdb

package conn

// rocksdb.go is the kind.RocksDB kvs implementation (grocksdb, cgo), built only with `-tags rocksdb`. For example
// (Homebrew's librocksdb is a shared library, so -lrocksdb is enough):
//
// 	SDKROOT=/Library/Developer/CommandLineTools/SDKs/MacOSX26.5.sdk \
// 	CGO_ENABLED=1 CGO_CFLAGS="-I/opt/homebrew/include" CGO_LDFLAGS="-L/opt/homebrew/lib -lrocksdb" \
// 	go build -tags rocksdb ./...
//
// SDKROOT works around the default MacOSX27.2.sdk, whose Security.tbd ld cannot read ("unknown architecture" for arm64e.x1).
//
// On Linux (WSL2 included), build RocksDB 11.x from source with its compression libraries (libsnappy, libz,
// liblz4, libzstd): grocksdb v1.11.1's build.sh uses 11.1.2, and distribution packages are older and may not match
// its C API. Then (with RocksDB installed under /usr/local):
//
// 	CGO_ENABLED=1 CGO_CFLAGS="-I/usr/local/include" \
// 	CGO_LDFLAGS="-L/usr/local/lib -lrocksdb -lstdc++ -lm -lz -lsnappy -llz4 -lzstd" \
// 	go build -tags rocksdb ./...

import (
	"bytes"
	"context"
	"fmt"
	"polystore_database/src/go/base/kind"

	"github.com/linxGnu/grocksdb"
)

// RocksDBAvailable reports whether the kind.RocksDB implementation is built in.
const RocksDBAvailable = true

type RocksDBStore struct {
	db   *grocksdb.DB
	opts *grocksdb.Options
	ro   *grocksdb.ReadOptions
	wo   *grocksdb.WriteOptions
}

func openRocksDB(_ context.Context, path string, blockCacheMB int) (*RocksDBStore, error) {
	if blockCacheMB <= 0 {
		blockCacheMB = 256
	}
	bbto := grocksdb.NewDefaultBlockBasedTableOptions()
	bbto.SetBlockCache(grocksdb.NewLRUCache(uint64(blockCacheMB) << 20))
	bbto.SetFilterPolicy(grocksdb.NewBloomFilter(10))
	opts := grocksdb.NewDefaultOptions()
	opts.SetBlockBasedTableFactory(bbto)
	opts.SetCreateIfMissing(true)
	// tickers for ReadCounters; timers stay off (they cost more)
	opts.EnableStatistics()
	opts.SetStatisticsLevel(grocksdb.StatisticsLevelExceptTimers)
	db, err := grocksdb.OpenDb(opts, path)
	if err != nil {
		opts.Destroy()
		return nil, fmt.Errorf("rocksdb open: %w", err)
	}
	wo := grocksdb.NewDefaultWriteOptions()
	wo.SetSync(true) // same as the kind.LevelDB implementation (Sync: true)
	return &RocksDBStore{db: db, opts: opts, ro: grocksdb.NewDefaultReadOptions(), wo: wo}, nil
}

// rocksTickers are the statistics ReadCounters reports.
var rocksTickers = map[string]grocksdb.TickerType{
	"block_cache_hit":                 grocksdb.TickerType_BLOCK_CACHE_HIT,
	"block_cache_miss":                grocksdb.TickerType_BLOCK_CACHE_MISS,
	"block_cache_data_hit":            grocksdb.TickerType_BLOCK_CACHE_DATA_HIT,
	"block_cache_data_miss":           grocksdb.TickerType_BLOCK_CACHE_DATA_MISS,
	"block_cache_index_hit":           grocksdb.TickerType_BLOCK_CACHE_INDEX_HIT,
	"block_cache_index_miss":          grocksdb.TickerType_BLOCK_CACHE_INDEX_MISS,
	"block_cache_filter_hit":          grocksdb.TickerType_BLOCK_CACHE_FILTER_HIT,
	"block_cache_filter_miss":         grocksdb.TickerType_BLOCK_CACHE_FILTER_MISS,
	"block_cache_data_bytes_insert":   grocksdb.TickerType_BLOCK_CACHE_DATA_BYTES_INSERT,
	"block_cache_index_bytes_insert":  grocksdb.TickerType_BLOCK_CACHE_INDEX_BYTES_INSERT,
	"block_cache_filter_bytes_insert": grocksdb.TickerType_BLOCK_CACHE_FILTER_BYTES_INSERT,
	"bloom_filter_useful":             grocksdb.TickerType_BLOOM_FILTER_USEFUL,
}

// ReadCounters reports block cache lookups and, as "read_bytes", the bytes of blocks read from table files
// into the block cache.
func (s *RocksDBStore) ReadCounters() (map[string]int64, error) {
	out := make(map[string]int64, len(rocksTickers)+1)
	for name, t := range rocksTickers {
		out[name] = int64(s.opts.GetTickerCount(t))
	}
	out["read_bytes"] = out["block_cache_data_bytes_insert"] + out["block_cache_index_bytes_insert"] + out["block_cache_filter_bytes_insert"]
	return out, nil
}

// Flush writes the memtable to table files and waits (the prefixes are not needed).
func (s *RocksDBStore) Flush([][]byte) error {
	fo := grocksdb.NewDefaultFlushOptions()
	defer fo.Destroy()
	fo.SetWait(true)
	return s.db.Flush(fo)
}

func (s *RocksDBStore) Kind() kind.Kind { return kind.RocksDB }
func (s *RocksDBStore) Close(_ context.Context) error {
	s.db.Close()
	s.ro.Destroy()
	s.wo.Destroy()
	s.opts.Destroy()
	return nil
}

func (s *RocksDBStore) Get(key []byte) ([]byte, bool, error) {
	v, err := s.db.Get(s.ro, key)
	if err != nil {
		return nil, false, err
	}
	defer v.Free()
	if !v.Exists() {
		return nil, false, nil
	}
	return append([]byte{}, v.Data()...), true, nil
}

// MultiGet reads keys with BatchedMultiGetCF on the default column family (it batches the filter and block
// reads of keys in the same block).
func (s *RocksDBStore) MultiGet(keys [][]byte, sorted bool) ([][]byte, []bool, error) {
	if len(keys) == 0 {
		return nil, nil, nil
	}
	ps, err := s.db.BatchedMultiGetCF(s.ro, s.db.GetDefaultColumnFamily(), sorted, keys...)
	if err != nil {
		return nil, nil, err
	}
	defer ps.Destroy()
	vals, found := make([][]byte, len(keys)), make([]bool, len(keys))
	for i, p := range ps {
		if p.Exists() {
			vals[i], found[i] = append([]byte{}, p.Data()...), true
		}
	}
	return vals, found, nil
}

func (s *RocksDBStore) Write(b *KVBatch) error {
	wb := grocksdb.NewWriteBatch()
	defer wb.Destroy()
	for _, op := range b.ops {
		if op.del {
			wb.Delete(op.key)
		} else {
			wb.Put(op.key, op.val)
		}
	}
	return s.db.Write(s.wo, wb)
}

func (s *RocksDBStore) Scan(start, limit []byte, fn func(key, val []byte) error) error {
	ro := grocksdb.NewDefaultReadOptions()
	defer ro.Destroy()
	if limit != nil {
		ro.SetIterateUpperBound(limit)
	}
	it := s.db.NewIterator(ro)
	defer it.Close()
	if start != nil {
		it.Seek(start)
	} else {
		it.SeekToFirst()
	}
	for ; it.Valid(); it.Next() {
		k, v := it.Key(), it.Value()
		// a Slice points to C memory, so pass a Go copy valid during the call
		key, val := append([]byte{}, k.Data()...), append([]byte{}, v.Data()...)
		k.Free()
		v.Free()
		if limit != nil && bytes.Compare(key, limit) >= 0 {
			break
		}
		if err := fn(key, val); err != nil {
			return err
		}
	}
	return it.Err()
}
