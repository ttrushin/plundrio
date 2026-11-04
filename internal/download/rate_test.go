package download

import (
	"math"
	"testing"
	"time"
)

// at is a fixed base instant. Tests advance from it explicitly rather than
// using time.Now(), so they are deterministic.
var at = time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

func TestRateWindowMeasuresCurrentSpeed(t *testing.T) {
	r := newRateWindow()
	r.Reset(at, 0)

	// 1 MB/s for five seconds.
	var got float64
	for i := 1; i <= 5; i++ {
		got = r.Observe(at.Add(time.Duration(i)*time.Second), int64(i)*1_000_000)
	}

	if math.Abs(got-1_000_000) > 1 {
		t.Errorf("speed = %.0f B/s, want 1000000", got)
	}
}

// TestRateWindowReportsZeroWhenStalled is the regression test for the defect
// that mattered: the old cumulative-average speed kept reporting a healthy
// figure long after a download died, and it only refreshed on ticks where
// bytes actually arrived. A stall detector reading that number is blind.
func TestRateWindowReportsZeroWhenStalled(t *testing.T) {
	r := newRateWindow()
	r.Reset(at, 0)

	// Ten seconds at 10 MB/s, so the "healthy" figure is large.
	now := at
	for i := 1; i <= 10; i++ {
		now = at.Add(time.Duration(i) * time.Second)
		r.Observe(now, int64(i)*10_000_000)
	}

	// Then nothing arrives at all. Once the window has rolled past the last
	// real progress, the reported speed must be exactly zero.
	stalled := int64(100_000_000)
	for i := 1; i <= 40; i++ {
		now = now.Add(time.Second)
		speed := r.Observe(now, stalled)
		if i >= int(rateWindowDuration/time.Second)+1 && speed != 0 {
			t.Fatalf("after %ds of no progress, speed = %.0f B/s, want 0", i, speed)
		}
	}

	if got := r.Observe(now.Add(time.Second), stalled); got != 0 {
		t.Errorf("fully stalled speed = %.0f B/s, want 0", got)
	}
}

// TestRateWindowIgnoresResumedPrefix covers the restart case. On resume the
// cumulative counter starts at whatever is already on disk; without a seeded
// baseline that prefix reads as having arrived instantaneously.
func TestRateWindowIgnoresResumedPrefix(t *testing.T) {
	r := newRateWindow()

	// Restarted with 8 GB already downloaded.
	const resumedAt = int64(8_000_000_000)
	r.Reset(at, resumedAt)

	// One second later, 1 MB more has arrived.
	got := r.Observe(at.Add(time.Second), resumedAt+1_000_000)

	if got > 2_000_000 {
		t.Errorf("speed after resume = %.0f B/s, want ~1000000 "+
			"(the resumed prefix must not count as throughput)", got)
	}
}

func TestRateWindowHandlesCounterGoingBackwards(t *testing.T) {
	r := newRateWindow()
	r.Reset(at, 5_000_000)

	// A download that had to restart from zero rather than resume.
	if got := r.Observe(at.Add(time.Second), 0); got != 0 {
		t.Errorf("speed = %.0f B/s, want 0 when the byte counter regresses", got)
	}
}

func TestRateWindowNeedsHistory(t *testing.T) {
	r := newRateWindow()
	r.Reset(at, 0)

	if got := r.Observe(at, 1_000_000); got != 0 {
		t.Errorf("speed with no elapsed time = %.0f B/s, want 0", got)
	}
}

// TestRateWindowForgetsOldBehaviour proves the window slides: a burst followed
// by a slow patch must report the slow rate, not a blend with the burst.
func TestRateWindowForgetsOldBehaviour(t *testing.T) {
	r := newRateWindow()
	r.Reset(at, 0)

	now := at
	bytes := int64(0)

	// Five seconds at 100 MB/s.
	for i := 0; i < 5; i++ {
		now = now.Add(time.Second)
		bytes += 100_000_000
		r.Observe(now, bytes)
	}

	// Then a full window's worth at 1 MB/s.
	var got float64
	for i := 0; i < int(rateWindowDuration/time.Second)+5; i++ {
		now = now.Add(time.Second)
		bytes += 1_000_000
		got = r.Observe(now, bytes)
	}

	if got > 2_000_000 {
		t.Errorf("speed = %.0f B/s, want ~1000000 — the window still "+
			"includes the opening burst", got)
	}
}

func TestEtaFrom(t *testing.T) {
	tests := []struct {
		name      string
		remaining int64
		speed     float64
		wantZero  bool
		wantAfter time.Duration
	}{
		{name: "steady", remaining: 10_000_000, speed: 1_000_000, wantAfter: 10 * time.Second},
		{name: "stalled has no honest eta", remaining: 10_000_000, speed: 0, wantZero: true},
		{name: "negative speed", remaining: 10_000_000, speed: -5, wantZero: true},
		{name: "nothing remaining", remaining: 0, speed: 1_000_000, wantZero: true},
		{name: "absurd projection is capped", remaining: math.MaxInt64, speed: 1, wantAfter: 30 * 24 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := etaFrom(at, tt.remaining, tt.speed)
			if tt.wantZero {
				if !got.IsZero() {
					t.Errorf("eta = %v, want zero time", got)
				}
				return
			}
			if got.IsZero() {
				t.Fatalf("eta = zero time, want %v after base", tt.wantAfter)
			}
			diff := got.Sub(at) - tt.wantAfter
			if diff < -time.Second || diff > time.Second {
				t.Errorf("eta = %v after base, want %v", got.Sub(at), tt.wantAfter)
			}
		})
	}
}
