//go:build !linux

package argvio

// currentRSS reports nothing where the current resident set size needs a
// platform API this package doesn't use: heartbeats then carry only the
// peak, from getrusage, where available.
func currentRSS() int64 { return 0 }
