package argvio

import (
	"bytes"
	"os"
	"strconv"
)

// currentRSS returns the process's resident set size now, in bytes, from
// /proc/self/statm (its second field, in pages), or 0 if it can't be read.
func currentRSS() int64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := bytes.Fields(b)
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseInt(string(fields[1]), 10, 64)
	if err != nil || pages <= 0 {
		return 0
	}
	return pages * int64(os.Getpagesize())
}
