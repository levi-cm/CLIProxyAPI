// Package clock provides the time base for local authority deadlines.
package clock

type Clock interface {
	Now() int64 // nanoseconds on the local boottime clock
}

type System struct{}
