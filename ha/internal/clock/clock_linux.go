//go:build linux

package clock

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// adjOffsetSSRead is ADJ_OFFSET_SS_READ: read the pending adjtime offset
// without changing anything, so it needs no privilege.
const adjOffsetSSRead = 0xa001

func (System) Now() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0
	}
	return ts.Nano()
}

// ReadDiscipline reads the kernel clock discipline without changing it.
func ReadDiscipline() (Discipline, error) {
	var tx unix.Timex
	if _, err := unix.Adjtimex(&tx); err != nil {
		return Discipline{}, fmt.Errorf("read clock discipline: %w", err)
	}
	ss := unix.Timex{Modes: adjOffsetSSRead}
	if _, err := unix.Adjtimex(&ss); err != nil {
		return Discipline{}, fmt.Errorf("read pending clock adjustment: %w", err)
	}
	return Discipline{
		Tick: int64(tx.Tick), Freq: int64(tx.Freq), Offset: int64(tx.Offset),
		Status: int32(tx.Status), Constant: int64(tx.Constant), Pending: int64(ss.Offset),
	}, nil
}
