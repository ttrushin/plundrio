package download

import (
	"sync"
	"time"
)

// rateWindowDuration is how far back the speed calculation looks. Long enough
// to ride out put.io's bursty HTTP delivery, short enough that a stall shows
// up before a watchdog's strike window elapses.
const rateWindowDuration = 30 * time.Second

// StallAfter is how long a downloading transfer may receive no bytes at all
// before it is considered stalled. It matches the rate window: once no bytes
// have arrived for a full window, the reported speed is genuinely zero rather
// than merely unmeasured, so calling it a stall is honest.
const StallAfter = rateWindowDuration

// rateSample is one observation of cumulative bytes at a point in time.
type rateSample struct {
	at    time.Time
	bytes int64
}

// rateWindow computes a download's CURRENT speed over a sliding time window.
//
// # Why this exists
//
// The speed reported here becomes rateDownload in the Transmission RPC
// response, which is what any watchdog reads to decide whether a download is
// worth keeping. Before 2026-08-28 it was computed as a cumulative average:
//
//	speed := float64(state.downloaded) / time.Since(state.StartTime).Seconds()
//
// That is the wrong shape for the job in three ways:
//
//  1. A download that ran fast and then died keeps reporting a healthy
//     average, because the average decays only as fast as elapsed time grows.
//     The one moment the number matters most is the moment it lies.
//
//  2. It cannot recover a sensible value after a resume. Restart mid-file and
//     the byte count jumps to the resumed prefix while the clock restarts at
//     zero, so the first sample reports an absurd speed.
//
//  3. It made the reported ETA equally wrong, since the ETA divides the
//     remaining bytes by it.
//
// A sliding window fixes all three: it forgets old behaviour, it needs no
// notion of when the download started, and seeding it with the resume offset
// (see Reset) means resumed bytes are never counted as throughput.
//
// # Reporting zero
//
// Speed must be published on every tick, including ticks where nothing
// arrived. The old code only updated speed when bytesDelta > 0, so a fully
// stalled download kept reporting its last healthy speed forever — the exact
// opposite of what a stall detector needs. Callers must not reintroduce that
// condition; TestRateWindowReportsZeroWhenStalled guards it.
type rateWindow struct {
	mu       sync.Mutex
	samples  []rateSample
	duration time.Duration
}

// newRateWindow creates a rate window over the default duration.
func newRateWindow() *rateWindow {
	return &rateWindow{duration: rateWindowDuration}
}

// Reset clears the window and seeds it with the current cumulative byte count.
//
// Call this when a download starts or resumes. Seeding matters: after a resume
// the byte counter starts at however much was already on disk, and without a
// baseline sample that prefix would be measured as having arrived instantly.
func (r *rateWindow) Reset(now time.Time, bytes int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.samples = []rateSample{{at: now, bytes: bytes}}
}

// Observe records a cumulative byte count and returns the current speed in
// bytes per second over the window.
//
// Returns 0 when there is not yet enough history to measure, and 0 when
// nothing has arrived across the window — a stalled download must report zero,
// not its last good value.
func (r *rateWindow) Observe(now time.Time, bytes int64) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.samples = append(r.samples, rateSample{at: now, bytes: bytes})

	// Drop samples that have fallen out of the window, but always keep at
	// least one older sample so there is something to measure against.
	cutoff := now.Add(-r.duration)
	drop := 0
	for drop < len(r.samples)-1 && r.samples[drop+1].at.Before(cutoff) {
		drop++
	}
	r.samples = r.samples[drop:]

	oldest := r.samples[0]
	elapsed := now.Sub(oldest.at).Seconds()
	if elapsed <= 0 {
		return 0
	}

	delta := bytes - oldest.bytes
	if delta <= 0 {
		// Stalled, or the counter went backwards (a restarted download that
		// could not resume). Either way the honest answer is zero.
		return 0
	}
	return float64(delta) / elapsed
}

// etaFrom returns the projected completion time for the remaining bytes at the
// given speed, or the zero time when no meaningful estimate exists.
//
// A zero time is meaningful to callers: it means "unknown", and the RPC layer
// omits the local override rather than publishing a fabricated ETA. A stalled
// download has no honest ETA, so it gets none.
func etaFrom(now time.Time, remaining int64, bytesPerSecond float64) time.Time {
	if remaining <= 0 || bytesPerSecond <= 0 {
		return time.Time{}
	}
	seconds := float64(remaining) / bytesPerSecond
	// Guard against an absurd projection overflowing the time arithmetic.
	if seconds > float64(30*24*3600) {
		seconds = float64(30 * 24 * 3600)
	}
	return now.Add(time.Duration(seconds * float64(time.Second)))
}
