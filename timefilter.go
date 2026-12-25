package main

import "math"

// timeFilter is the clock filter of the Sendspin specification: a Kalman
// filter that tracks the offset between the server's clock and ours, and how
// fast it drifts. All times are in microseconds.
type timeFilter struct {
	offset, drift float64
	pOO, pOD, pDD float64
	lastUpdate    int64
	count         int
	useDrift      bool
}

const (
	processStdDev      = 0.0
	driftProcessStdDev = 1e-11
	forgetFactor       = 2.0
	adaptiveCutoff     = 3.0
	minSamples         = 100
	driftSignificance  = 2.0
	maxErrorScale      = 0.5
)

func newTimeFilter() *timeFilter { return &timeFilter{pOO: math.Inf(1)} }

// Count is the number of measurements that were used.
func (f *timeFilter) Count() int { return f.count }

// Update feeds one measurement: the offset observed by an exchange, the
// worst-case error of it (half the round trip), and our time when it ended.
func (f *timeFilter) Update(measurement, maxError, timeAdded int64) {
	if timeAdded <= f.lastUpdate || maxError <= 0 {
		return
	}
	dt := float64(timeAdded - f.lastUpdate)
	f.lastUpdate = timeAdded
	m := float64(measurement)
	r := math.Pow(maxErrorScale*float64(maxError), 2)

	switch f.count {
	case 0:
		f.offset, f.pOO, f.drift, f.count = m, r, 0, 1
		return
	case 1:
		f.drift = (m - f.offset) / dt
		f.pDD = (f.pOO + r) / (dt * dt)
		f.offset, f.pOO, f.count = m, r, 2
		return
	}

	offsetP := f.offset + f.drift*dt
	pOOp := f.pOO + 2*f.pOD*dt + f.pDD*dt*dt + processStdDev*processStdDev*dt
	pODp := f.pOD + f.pDD*dt
	pDDp := f.pDD + driftProcessStdDev*driftProcessStdDev*dt

	y := m - offsetP
	if f.count < minSamples {
		f.count++
	} else if math.Abs(y) > adaptiveCutoff*float64(maxError) {
		g := forgetFactor * forgetFactor
		pOOp, pODp, pDDp = pOOp*g, pODp*g, pDDp*g
	}

	s := pOOp + r
	ko, kd := pOOp/s, pODp/s
	f.offset = offsetP + ko*y
	f.drift += kd * y
	f.pOO = pOOp - ko*pOOp
	f.pOD = pODp - kd*pOOp
	f.pDD = pDDp - kd*pODp
	f.useDrift = f.drift*f.drift > driftSignificance*driftSignificance*f.pDD
}

func (f *timeFilter) driftUsed() float64 {
	if f.useDrift {
		return f.drift
	}
	return 0
}

// ServerTime converts our clock to the server's.
func (f *timeFilter) ServerTime(client int64) int64 {
	return client + roundAway(f.offset+f.driftUsed()*float64(client-f.lastUpdate))
}

// ClientTime converts the server's clock to ours.
func (f *timeFilter) ClientTime(server int64) int64 {
	d := f.driftUsed()
	return roundAway((float64(server) - f.offset + d*float64(f.lastUpdate)) / (1 + d))
}

// roundAway rounds to the nearest integer, halves away from zero.
func roundAway(v float64) int64 { return int64(math.Round(v)) }

// measure turns the four timestamps of one exchange into a measurement:
// t1 we sent, t2 the server received, t3 the server sent, t4 we received. The
// divisions truncate towards zero, as the specification says.
func measure(t1, t2, t3, t4 int64) (measurement, maxError, timeAdded int64) {
	return ((t2 - t1) + (t3 - t4)) / 2, ((t4 - t1) - (t3 - t2)) / 2, t4
}
