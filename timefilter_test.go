package main

import (
	"math"
	"testing"
)

func TestMeasureFollowsTheSpecification(t *testing.T) {
	// the client's clock is 1000 behind the server's, and each way takes 50
	m, e, added := measure(10_000, 11_050, 11_060, 10_110)
	if m != 1000 || e != 50 || added != 10_110 {
		t.Errorf("measure = %d, %d, %d, want 1000, 50, 10110", m, e, added)
	}
	// division truncates towards zero
	if m, _, _ := measure(0, 1, 1, 2); m != 0 {
		t.Errorf("measurement = %d, want 0 (truncated)", m)
	}
	if m, _, _ := measure(0, -3, -3, 0); m != -3 {
		t.Errorf("measurement = %d, want -3", m)
	}
}

func TestFirstMeasurementsSetOffsetAndDrift(t *testing.T) {
	f := newTimeFilter()
	if f.Count() != 0 {
		t.Fatal("a new filter has no measurements")
	}
	f.Update(1000, 50, 10_000)
	if f.Count() != 1 || f.offset != 1000 || f.drift != 0 {
		t.Errorf("after one: count %d offset %v drift %v", f.Count(), f.offset, f.drift)
	}
	f.Update(1010, 50, 20_000) // 10 µs more offset over 10000 µs
	if f.Count() != 2 || f.offset != 1010 || math.Abs(f.drift-0.001) > 1e-12 {
		t.Errorf("after two: count %d offset %v drift %v, want 1010 and 0.001", f.Count(), f.offset, f.drift)
	}
}

func TestMeasurementsThatCannotBeUsedAreDiscarded(t *testing.T) {
	f := newTimeFilter()
	f.Update(1000, 0, 10_000)  // no error margin
	f.Update(1000, -5, 10_000) // negative
	if f.Count() != 0 {
		t.Errorf("count = %d, want 0", f.Count())
	}
	f.Update(1000, 50, 10_000)
	f.Update(2000, 50, 10_000) // not later than the last one
	f.Update(2000, 50, 9_000)  // earlier
	if f.Count() != 1 || f.offset != 1000 {
		t.Errorf("count %d offset %v, want the first measurement only", f.Count(), f.offset)
	}
}

func TestFilterConvergesOnAConstantOffset(t *testing.T) {
	f := newTimeFilter()
	const offset = 123_456
	for i := 1; i <= 200; i++ {
		jitter := int64(i%7) * 3 // the two ways differ a little
		t1 := int64(i) * 100_000
		t2 := t1 + offset + 400 + jitter
		t3 := t2 + 20
		t4 := t3 - offset + 400 - jitter
		f.Update(measure(t1, t2, t3, t4))
	}
	if f.Count() < 100 || math.Abs(f.offset-offset) > 50 {
		t.Errorf("count %d offset %v, want about %d", f.Count(), f.offset, offset)
	}
	if f.useDrift {
		t.Errorf("a clock without drift must not use one: drift %v", f.drift)
	}
	// the conversions are the inverse of each other
	client := int64(5_000_000)
	if back := f.ClientTime(f.ServerTime(client)); back < client-1 || back > client+1 {
		t.Errorf("round trip: %d -> %d", client, back)
	}
}

func TestFilterTracksADriftingClock(t *testing.T) {
	f := newTimeFilter()
	const driftPPM = 50.0 // the server's clock runs 50 ppm faster
	for i := 1; i <= 400; i++ {
		t1 := int64(i) * 1_000_000
		off := int64(10_000 + driftPPM*1e-6*float64(t1))
		t2 := t1 + off + 300
		t3 := t2 + 10
		t4 := t3 - off + 300
		f.Update(measure(t1, t2, t3, t4))
	}
	if !f.useDrift || math.Abs(f.drift-driftPPM*1e-6) > 1e-6 {
		t.Errorf("useDrift %v drift %v, want about %v", f.useDrift, f.drift, driftPPM*1e-6)
	}
	// the converted time follows the drift beyond the last measurement
	later := f.lastUpdate + 10_000_000
	want := later + int64(10_000+driftPPM*1e-6*float64(later))
	if got := f.ServerTime(later); got < want-100 || got > want+100 {
		t.Errorf("server time = %d, want about %d", got, want)
	}
}

func TestRoundingIsAwayFromZero(t *testing.T) {
	for in, want := range map[float64]int64{0.5: 1, -0.5: -1, 1.4: 1, -1.6: -2, 2.5: 3} {
		if got := roundAway(in); got != want {
			t.Errorf("roundAway(%v) = %d, want %d", in, got, want)
		}
	}
}
