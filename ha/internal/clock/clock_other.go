//go:build !linux

package clock

import "time"

var started = time.Now()

func (System) Now() int64 {
	return time.Since(started).Nanoseconds() + 1
}
