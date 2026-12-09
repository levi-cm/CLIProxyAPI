package clock

import "math"

// Discipline is the kernel clock discipline state that steers the boottime
// clock. It bounds how far the clock rate can differ from the oscillator.
type Discipline struct {
	Tick     int64 // microseconds added per USER_HZ tick; nominal 10000
	Freq     int64 // frequency offset in ppm with a 16-bit fraction
	Offset   int64 // PLL offset still being slewed; ns with StatusNano, else µs
	Status   int32 // STA_* flags
	Constant int64 // PLL time constant
	Pending  int64 // adjtime offset still being slewed, in µs
}

const (
	nominalTick     = 10000 // µs per tick at USER_HZ 100
	statusPPSTime   = 0x0004
	statusPPSSignal = 0x0100
	statusNano      = 0x2000
	pllShift        = 2      // the kernel's SHIFT_PLL
	singleShotRate  = 500e-6 // the kernel slews adjtime offsets at 500 µs/s
)

// RateBound returns the largest rate change, as a fraction, that the current
// discipline applies to the clock. The oscillator's own error is not
// included. The value is a snapshot: a time daemon can change it at any
// moment, so the host must also cap its slew rate.
func (d Discipline) RateBound() float64 {
	rate := math.Abs(float64(d.Tick-nominalTick)) / nominalTick
	rate += math.Abs(float64(d.Freq)) / 65536 / 1e6
	if d.Offset != 0 {
		offset := math.Abs(float64(d.Offset))
		if d.Status&statusNano == 0 {
			offset *= 1e3
		}
		// The PLL applies offset >> (SHIFT_PLL + constant) per second, or the
		// whole offset at once while it follows a PPS signal.
		if d.Status&statusPPSTime == 0 || d.Status&statusPPSSignal == 0 {
			offset /= math.Exp2(float64(pllShift + max(d.Constant, 0)))
		}
		rate += offset / 1e9
	}
	if d.Pending != 0 {
		rate += singleShotRate
	}
	return rate
}
