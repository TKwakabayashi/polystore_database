//go:build unix

package runner

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// procMemory returns this process's peak resident memory since it started and, on Linux, its current resident
// memory (bytes; ok false when unknown). It includes what Go's heap does not: the C++ memory of RocksDB.
func procMemory() (maxRSS, rss uint64, rssOK bool) {
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) == nil {
		maxRSS = uint64(ru.Maxrss)
		if runtime.GOOS != "darwin" { // Linux reports kilobytes, macOS bytes
			maxRSS *= 1024
		}
	}
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 1 {
			if pages, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				return maxRSS, pages * uint64(os.Getpagesize()), true
			}
		}
	}
	return maxRSS, 0, false
}
