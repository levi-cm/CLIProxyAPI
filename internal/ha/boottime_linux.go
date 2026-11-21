//go:build linux

package ha

import (
	"time"

	"golang.org/x/sys/unix"
)

var processStart = time.Now()

// nowBoottimeNs reads CLOCK_BOOTTIME, the clock the agent uses for valid_until.
func nowBoottimeNs() int64 {
	var ts unix.Timespec
	if errClock := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); errClock != nil {
		// Unreachable on supported kernels; fall back to the monotonic clock.
		return int64(time.Since(processStart))
	}
	return ts.Nano()
}
