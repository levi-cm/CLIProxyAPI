//go:build !linux

package clock

import (
	"errors"
	"time"
)

var started = time.Now()

func (System) Now() int64 {
	return time.Since(started).Nanoseconds() + 1
}

// ReadDiscipline fails outside Linux: the rate bound cannot be checked, so
// the agent never campaigns.
func ReadDiscipline() (Discipline, error) {
	return Discipline{}, errors.New("clock discipline is only readable on Linux")
}
