//go:build !linux

package ha

import "time"

var processStart = time.Now()

// nowBoottimeNs falls back to the process-relative monotonic clock off Linux.
// HA mode is only supported on Linux, where the agent shares CLOCK_BOOTTIME.
func nowBoottimeNs() int64 {
	return int64(time.Since(processStart))
}
