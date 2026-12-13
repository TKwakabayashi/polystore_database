//go:build !unix

package runner

// procMemory is unknown outside Unix.
func procMemory() (maxRSS, rss uint64, rssOK bool) { return 0, 0, false }
