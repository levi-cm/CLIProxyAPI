package clock

import (
	"math"
	"testing"
)

func TestDisciplineRateBound(t *testing.T) {
	for _, test := range []struct {
		name string
		d    Discipline
		ppm  float64
	}{
		{"idle", Discipline{Tick: 10000}, 0},
		{"lab VM", Discipline{Tick: 10000, Status: 0x40, Constant: 2}, 0},
		{"tick slew", Discipline{Tick: 10010}, 1000},
		{"slow tick", Discipline{Tick: 9000}, 100000},
		{"frequency", Discipline{Tick: 10000, Freq: -25 * 65536}, 25},
		{"PLL microseconds", Discipline{Tick: 10000, Offset: 400, Constant: 0}, 100},
		{"PLL nanoseconds", Discipline{Tick: 10000, Offset: -400000, Status: statusNano, Constant: 2}, 25},
		{"PLL negative constant", Discipline{Tick: 10000, Offset: 400, Constant: -3}, 100},
		{"PPS locked", Discipline{Tick: 10000, Offset: 400, Status: statusPPSTime | statusPPSSignal, Constant: 6}, 400},
		{"PPS time without signal", Discipline{Tick: 10000, Offset: 400, Status: statusPPSTime, Constant: 0}, 100},
		{"adjtime", Discipline{Tick: 10000, Pending: -20}, 500},
		{"sum", Discipline{Tick: 10001, Freq: 10 * 65536, Offset: 40, Constant: 0, Pending: 1}, 100 + 10 + 10 + 500},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.d.RateBound() * 1e6; math.Abs(got-test.ppm) > 1e-6 {
				t.Fatalf("RateBound() = %g ppm, want %g", got, test.ppm)
			}
		})
	}
}

func TestReadDisciplineOnHost(t *testing.T) {
	d, err := ReadDiscipline()
	if err != nil {
		t.Skipf("clock discipline unavailable: %v", err)
	}
	if d.Tick <= 0 {
		t.Fatalf("tick = %d, want a positive nominal tick", d.Tick)
	}
	t.Logf("discipline %+v, bound %.1f ppm", d, d.RateBound()*1e6)
}
