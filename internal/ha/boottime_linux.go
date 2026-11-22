//go:build linux

package ha

import "golang.org/x/sys/unix"

// nowBoottimeNs reads CLOCK_BOOTTIME, the clock the agent uses for valid_until.
func nowBoottimeNs() int64 {
	var ts unix.Timespec
	if errClock := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); errClock != nil {
		// The agent deadline cannot be compared to another clock origin.
		return 0
	}
	return ts.Nano()
}
