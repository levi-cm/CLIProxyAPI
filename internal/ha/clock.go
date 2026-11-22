package ha

import "time"

// Timer is the subset of *time.Timer used by the client.
type Timer interface {
	Stop() bool
}

// Clock supplies CLOCK_BOOTTIME readings and timers. Tests inject a fake.
type Clock interface {
	// NowBoottimeNs returns the current CLOCK_BOOTTIME reading in nanoseconds, or zero on failure.
	NowBoottimeNs() int64
	// AfterFunc calls f in its own goroutine after d.
	AfterFunc(d time.Duration, f func()) Timer
}

type systemClock struct{}

// SystemClock returns the production clock (CLOCK_BOOTTIME on Linux).
func SystemClock() Clock { return systemClock{} }

func (systemClock) NowBoottimeNs() int64 { return nowBoottimeNs() }

func (systemClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }
