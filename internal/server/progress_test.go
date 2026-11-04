package server

import (
	"math"
	"testing"
	"time"

	"github.com/elsbrock/plundrio/internal/download"
)

// newTestTransferCtx builds a TransferContext in the state the progress
// calculator needs to see. completedFiles cannot be set from another package,
// so tests that exercise the file-count fallback pass totalSize == 0 and
// accept completedFiles == 0; coordinator_test.go covers the counting path
// from inside the download package.
//
// Bytes it adds arrived just now, as they would from a live download.
func newTestTransferCtx(state download.TransferLifecycleState, totalFiles int32, totalSize, downloadedSize int64) *download.TransferContext {
	ctx := download.NewTransferContext(0, totalFiles, state)
	ctx.SetTotalSize(totalSize)
	ctx.AddDownloadedBytes(downloadedSize)
	if downloadedSize > 0 {
		ctx.MarkProgress(time.Now())
	}
	return ctx
}

func TestCalculateProgress(t *testing.T) {
	tests := []struct {
		name              string
		input             progressInput
		wantPercentDone   float64
		wantStatus        int
		wantLeftUntilDone int64
	}{
		// -------------------------------------------------------------
		// Fetch phase: put.io pulling from the swarm, mapped to 0-50%.
		// -------------------------------------------------------------
		{
			name:              "fetch phase, putio 0%",
			input:             progressInput{PutioPercentDone: 0, PutioStatus: "DOWNLOADING", PutioSize: 1000},
			wantPercentDone:   0.0,
			wantStatus:        trStatusDownload,
			wantLeftUntilDone: 1000,
		},
		{
			name:              "fetch phase, putio 50%",
			input:             progressInput{PutioPercentDone: 50, PutioStatus: "DOWNLOADING", PutioSize: 1000},
			wantPercentDone:   0.25,
			wantStatus:        trStatusDownload,
			wantLeftUntilDone: 750, // derived from 25%, NOT the 500 real bytes
		},
		{
			name:              "fetch phase, putio 100% but not yet picked up",
			input:             progressInput{PutioPercentDone: 100, PutioStatus: "DOWNLOADING", PutioSize: 1000},
			wantPercentDone:   0.5,
			wantStatus:        trStatusDownload,
			wantLeftUntilDone: 500,
		},
		{
			// The 2026-08-28 regression. This case used to return 1.0/0 and
			// Radarr showed 100% before falling back to ~12%.
			name:              "fetch done, COMPLETED, no context yet",
			input:             progressInput{PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 1000},
			wantPercentDone:   0.5,
			wantStatus:        trStatusDownloadWaiting,
			wantLeftUntilDone: 500,
		},
		{
			name:              "fetch done, SEEDING, no context yet",
			input:             progressInput{PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000},
			wantPercentDone:   0.5,
			wantStatus:        trStatusDownloadWaiting,
			wantLeftUntilDone: 500,
		},
		{
			// put.io can report SEEDING with a stale percent_done. The status
			// must win, or progress lurches backwards at the phase boundary.
			name:              "SEEDING outranks a stale percent_done",
			input:             progressInput{PutioPercentDone: 0, PutioStatus: "SEEDING", PutioSize: 1000},
			wantPercentDone:   0.5,
			wantStatus:        trStatusDownloadWaiting,
			wantLeftUntilDone: 500,
		},
		{
			name:              "fetch phase, queued at put.io",
			input:             progressInput{PutioPercentDone: 0, PutioStatus: "IN_QUEUE", PutioSize: 1000},
			wantPercentDone:   0.0,
			wantStatus:        trStatusDownloadWaiting,
			wantLeftUntilDone: 1000,
		},
		{
			name:              "fetch phase, put.io error",
			input:             progressInput{PutioPercentDone: 30, PutioStatus: "ERROR", PutioSize: 1000},
			wantPercentDone:   0.15,
			wantStatus:        trStatusStopped,
			wantLeftUntilDone: 850,
		},
		{
			name:              "fetch phase, unknown size",
			input:             progressInput{PutioPercentDone: 40, PutioStatus: "DOWNLOADING", PutioSize: 0},
			wantPercentDone:   0.2,
			wantStatus:        trStatusDownload,
			wantLeftUntilDone: 0,
		},

		// -------------------------------------------------------------
		// Local phase: a context exists, mapped to 50-100%.
		// -------------------------------------------------------------
		{
			// Zero bytes and no progress timestamp means no worker has
			// picked this up yet -- the pool is busy. Reporting
			// "downloading" with a frozen byte count is what Decluttarr's
			// remove_slow strikes; download-waiting is both honest and
			// skipped by it. The Gorge sat exactly here on 2026-08-30.
			name: "local phase, 0% downloaded -- queued, not downloading",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleDownloading, 1, 1000, 0),
			},
			wantPercentDone:   0.5,
			wantStatus:        trStatusDownloadWaiting,
			wantLeftUntilDone: 500,
		},
		{
			name: "local phase, 50% downloaded",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleDownloading, 1, 1000, 500),
			},
			wantPercentDone:   0.75,
			wantStatus:        trStatusDownload,
			wantLeftUntilDone: 250,
		},
		{
			// The local file total and the put.io torrent size differ (the
			// torrent carries extras we do not fetch). leftUntilDone is
			// derived from the reported size, so it stays consistent.
			name: "local phase, local total differs from torrent size",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 20270,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleDownloading, 1, 19174, 9028),
			},
			wantPercentDone:   0.5 + (9028.0/19174.0)*0.5,
			wantStatus:        trStatusDownload,
			wantLeftUntilDone: int64(math.Round(20270 * (1 - (0.5 + (9028.0/19174.0)*0.5)))),
		},
		{
			name: "local phase, file-count fallback when sizes unknown",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleDownloading, 2, 0, 0),
			},
			wantPercentDone:   0.5,
			wantStatus:        trStatusDownloadWaiting,
			wantLeftUntilDone: 500,
		},
		{
			// Files are all on disk; cleanup hooks still running. Safe to
			// import, so report done rather than making the *arr guess.
			name: "local phase, Completed reports done",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleCompleted, 1, 1000, 1000),
			},
			wantPercentDone:   1.0,
			wantStatus:        trStatusSeed,
			wantLeftUntilDone: 0,
		},
		{
			// A contradictory put.io status must not drag a locally complete
			// transfer back to "queued".
			name: "local phase, Completed ignores stale IN_QUEUE",
			input: progressInput{
				PutioPercentDone: 0, PutioStatus: "IN_QUEUE", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleCompleted, 1, 1000, 1000),
			},
			wantPercentDone:   1.0,
			wantStatus:        trStatusSeed,
			wantLeftUntilDone: 0,
		},
		{
			name: "local phase, Processed reports seeding",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleProcessed, 1, 1000, 1000),
			},
			wantPercentDone:   1.0,
			wantStatus:        trStatusSeed,
			wantLeftUntilDone: 0,
		},
		{
			name: "local phase, Failed reports stopped",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleFailed, 1, 1000, 200),
			},
			wantPercentDone:   0.6,
			wantStatus:        trStatusStopped,
			wantLeftUntilDone: 400,
		},
		{
			name: "local phase, Cancelled reports stopped",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleCancelled, 1, 1000, 200),
			},
			wantPercentDone:   0.6,
			wantStatus:        trStatusStopped,
			wantLeftUntilDone: 400,
		},
		{
			// Over-reported bytes must not push progress past 100%.
			name: "local phase, downloaded exceeds total",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleDownloading, 1, 1000, 5000),
			},
			wantPercentDone:   1.0,
			wantStatus:        trStatusDownload,
			wantLeftUntilDone: 0,
		},
		{
			// A context with no files still contributes no local progress,
			// but its lifecycle state is honoured.
			name: "downloading context with no files reports fetch progress only",
			input: progressInput{
				PutioPercentDone: 60, PutioStatus: "DOWNLOADING", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleDownloading, 0, 0, 0),
			},
			wantPercentDone:   0.3,
			wantStatus:        trStatusDownloadWaiting,
			wantLeftUntilDone: 700,
		},
		{
			// The regression this guards: a transfer restored after a restart
			// has a context with ZERO files driven to Processed. Gating the
			// context branch on TotalFiles > 0 made plundrio report "done" in
			// its own UI while telling Radarr "downloading, 50%".
			name: "processed context with no files is done, not 50%",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleProcessed, 0, 0, 0),
			},
			wantPercentDone:   1.0,
			wantStatus:        trStatusSeed,
			wantLeftUntilDone: 0,
		},
		{
			// put.io listed no files at all: the transfer is Failed with a
			// zero-file context. It must read stopped, not "downloading, 50%".
			name: "failed context with no files is stopped",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleFailed, 0, 0, 0),
			},
			wantPercentDone:   0.5,
			wantStatus:        trStatusStopped,
			wantLeftUntilDone: 500,
		},
		{
			// The source vanished with no proof of a local copy. Never done,
			// never downloading: stopped, with the values torrent-get's
			// applyReviewStatus reports.
			name: "review hold is stopped and never done",
			input: progressInput{
				PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 1000,
				TransferCtx: newTestTransferCtx(download.TransferLifecycleNeedsReview, 0, 0, 0),
			},
			wantPercentDone:   0.5,
			wantStatus:        trStatusStopped,
			wantLeftUntilDone: 1000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateProgress(tt.input)

			if math.Abs(got.PercentDone-tt.wantPercentDone) > 1e-9 {
				t.Errorf("PercentDone = %f, want %f", got.PercentDone, tt.wantPercentDone)
			}
			if got.Status != tt.wantStatus {
				t.Errorf("Status = %d, want %d", got.Status, tt.wantStatus)
			}
			if got.LeftUntilDone != tt.wantLeftUntilDone {
				t.Errorf("LeftUntilDone = %d, want %d", got.LeftUntilDone, tt.wantLeftUntilDone)
			}

			// The consistency rule, asserted on every case that can move. A
			// review hold is stopped and mirrors applyReviewStatus instead.
			if tt.input.TransferCtx == nil || tt.input.TransferCtx.GetState() != download.TransferLifecycleNeedsReview {
				assertFieldsAgree(t, tt.input.PutioSize, got)
			}
		})
	}
}

// assertFieldsAgree enforces the rule documented on calculateProgress: a
// consumer that computes progress from the byte fields must get the same
// answer as one that reads percentDone. Radarr does the former, so any drift
// here is invisible locally and wrong two systems downstream.
func assertFieldsAgree(t *testing.T, size int, got progressResult) {
	t.Helper()
	if size <= 0 {
		return
	}
	byteFraction := float64(int64(size)-got.LeftUntilDone) / float64(size)
	// LeftUntilDone is a whole number of bytes, so the two views can differ by
	// at most one byte's worth of rounding. Anything larger is real drift.
	tolerance := 1.0/float64(size) + 1e-9
	if math.Abs(byteFraction-got.PercentDone) > tolerance {
		t.Errorf("byte-derived progress %.6f disagrees with PercentDone %.6f "+
			"(size=%d leftUntilDone=%d)", byteFraction, got.PercentDone, size, got.LeftUntilDone)
	}
}

// TestProgressNeverGoesBackwards walks a transfer through its whole lifecycle
// and asserts that neither percentDone nor the byte-derived progress ever
// decreases.
//
// This is the regression test for the 2026-08-28 live failure: reported
// progress hit 100% the moment put.io finished fetching, then collapsed to
// ~12% when the local download began. Decluttarr derives speed from the change
// in (size - sizeleft), so the backwards step read as a large negative rate
// and struck a healthy transfer.
func TestProgressNeverGoesBackwards(t *testing.T) {
	const (
		torrentSize = int64(20270)
		localSize   = int64(19174)
	)

	type step struct {
		name  string
		input progressInput
	}

	var steps []step

	// Phase 1: put.io fetches from the swarm.
	for pct := 0; pct <= 100; pct += 10 {
		steps = append(steps, step{
			name: "fetch",
			input: progressInput{
				PutioPercentDone: pct,
				PutioStatus:      "DOWNLOADING",
				PutioSize:        int(torrentSize),
			},
		})
	}

	// The gap: put.io is done, the download manager has not picked it up yet.
	// This is the exact state that used to report 100%.
	steps = append(steps, step{
		name: "handover",
		input: progressInput{
			PutioPercentDone: 100,
			PutioStatus:      "SEEDING",
			PutioSize:        int(torrentSize),
		},
	})

	// Phase 2: plundrio pulls the file down.
	for _, downloaded := range []int64{0, 1000, 5000, 9028, 15000, localSize} {
		steps = append(steps, step{
			name: "local",
			input: progressInput{
				PutioPercentDone: 100,
				PutioStatus:      "SEEDING",
				PutioSize:        int(torrentSize),
				TransferCtx: newTestTransferCtx(
					download.TransferLifecycleDownloading, 1, localSize, downloaded),
			},
		})
	}

	// Cleanup, then fully processed.
	steps = append(steps,
		step{name: "completing", input: progressInput{
			PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: int(torrentSize),
			TransferCtx: newTestTransferCtx(download.TransferLifecycleCompleted, 1, localSize, localSize),
		}},
		step{name: "processed", input: progressInput{
			PutioPercentDone: 100, PutioStatus: "SEEDING", PutioSize: int(torrentSize),
			TransferCtx: newTestTransferCtx(download.TransferLifecycleProcessed, 1, localSize, localSize),
		}},
	)

	lastPercent := -1.0
	lastDone := int64(-1)

	for i, s := range steps {
		got := calculateProgress(s.input)
		done := torrentSize - got.LeftUntilDone

		if got.PercentDone < lastPercent {
			t.Fatalf("step %d (%s): PercentDone went backwards, %.4f -> %.4f",
				i, s.name, lastPercent, got.PercentDone)
		}
		if done < lastDone {
			t.Fatalf("step %d (%s): byte progress went backwards, %d -> %d "+
				"(Decluttarr would read this as a negative download rate)",
				i, s.name, lastDone, done)
		}
		assertFieldsAgree(t, int(torrentSize), got)

		lastPercent = got.PercentDone
		lastDone = done
	}

	if lastPercent != 1.0 {
		t.Errorf("final PercentDone = %f, want 1.0", lastPercent)
	}
	if lastDone != torrentSize {
		t.Errorf("final bytes done = %d, want %d", lastDone, torrentSize)
	}
}

// TestFetchPhaseNeverReportsSeeding guards the rule that an incomplete
// transfer must never be reported as seeding: an *arr that sees "seeding" may
// decide the item is ready to import, and during the fetch phase there is
// nothing on local disk to import.
// TestFetchUsesExactBytesNotIntegerPercent guards the granularity fix.
//
// put.io reports percent_done as an integer, so on a 31.6 GB torrent one
// percent is 316 MB. A percent-derived bar jumps 316 MB at a time and sits
// still in between, which reads as 0 KB/s to anything deriving a rate from the
// reported byte count — measured live: 254 MB fetched in 91s, reported bytes
// unmoved. The same API response carries an exact `downloaded` byte count.
func TestFetchUsesExactBytesNotIntegerPercent(t *testing.T) {
	const size = 31_591_235_149

	// Between integer percent boundaries the exact byte count must still move.
	a := calculateProgress(progressInput{
		PutioPercentDone: 4, PutioStatus: "DOWNLOADING",
		PutioSize: size, PutioDownloaded: 1_300_000_000,
	})
	b := calculateProgress(progressInput{
		PutioPercentDone: 4, PutioStatus: "DOWNLOADING",
		PutioSize: size, PutioDownloaded: 1_550_000_000,
	})

	if b.PercentDone <= a.PercentDone {
		t.Errorf("progress did not move for 250 MB of real data "+
			"(%.6f -> %.6f); the integer percent is being used instead of bytes",
			a.PercentDone, b.PercentDone)
	}
	if b.LeftUntilDone >= a.LeftUntilDone {
		t.Errorf("leftUntilDone did not move for 250 MB of real data (%d -> %d); "+
			"this is the field Decluttarr derives a speed from",
			a.LeftUntilDone, b.LeftUntilDone)
	}

	// The fetch phase still maps onto 0-50%.
	if b.PercentDone > fetchPhaseShare {
		t.Errorf("PercentDone %.4f exceeds the phase boundary", b.PercentDone)
	}
	assertFieldsAgree(t, size, b)

	// Falls back to the integer percent when put.io omits the byte count.
	fallback := calculateProgress(progressInput{
		PutioPercentDone: 40, PutioStatus: "DOWNLOADING", PutioSize: 1000,
	})
	if fallback.PercentDone != 0.2 {
		t.Errorf("fallback PercentDone = %f, want 0.2", fallback.PercentDone)
	}

	// A stale integer percent must not override a real byte count.
	stale := calculateProgress(progressInput{
		PutioPercentDone: 0, PutioStatus: "DOWNLOADING",
		PutioSize: 1000, PutioDownloaded: 500,
	})
	if stale.PercentDone != 0.25 {
		t.Errorf("PercentDone = %f, want 0.25 from the byte count", stale.PercentDone)
	}
}

// TestCompletedAndCachedTransfers covers the two shapes the byte-derived
// fetch fraction must survive, neither of which looks like a normal download.
//
//  1. A COMPLETED or SEEDING transfer. put.io stops maintaining `downloaded`
//     as a live counter once a transfer finishes, and has been seen to report
//     it as 0, as the full size, or as MORE than the size (a torrent that
//     re-fetched pieces). None of those may drag the fetch fraction below 1.0
//     — doing so would send reported progress backwards at the exact moment
//     the local download begins, which is the original 2026-08-28 bug.
//
//  2. An "instant" transfer. put.io often already holds a popular torrent, so
//     the transfer goes from created to COMPLETED in seconds. There is no
//     gradual fetch phase at all: progress must step straight to the phase
//     boundary and stay there, never overshooting to 100%.
func TestCompletedAndCachedTransfers(t *testing.T) {
	const size = 20_000_000_000

	tests := []struct {
		name       string
		in         progressInput
		wantPct    float64
		wantStatus int
	}{
		{
			name: "completed, downloaded matches size",
			in: progressInput{PutioStatus: "COMPLETED", PutioPercentDone: 100,
				PutioSize: size, PutioDownloaded: size},
			wantPct: 0.5, wantStatus: trStatusDownloadWaiting,
		},
		{
			// The cached case: put.io never counted bytes because it never
			// fetched any. Falling through to downloaded/size would report 0%.
			name: "cached instant, COMPLETED with downloaded 0",
			in: progressInput{PutioStatus: "COMPLETED", PutioPercentDone: 100,
				PutioSize: size, PutioDownloaded: 0},
			wantPct: 0.5, wantStatus: trStatusDownloadWaiting,
		},
		{
			name: "cached instant, COMPLETED with a stale 0 percent too",
			in: progressInput{PutioStatus: "COMPLETED", PutioPercentDone: 0,
				PutioSize: size, PutioDownloaded: 0},
			wantPct: 0.5, wantStatus: trStatusDownloadWaiting,
		},
		{
			name: "seeding, downloaded 0",
			in: progressInput{PutioStatus: "SEEDING", PutioPercentDone: 100,
				PutioSize: size, PutioDownloaded: 0},
			wantPct: 0.5, wantStatus: trStatusDownloadWaiting,
		},
		{
			// A torrent that re-fetched pieces can report more bytes than the
			// torrent's size. Must clamp, not overshoot the phase boundary.
			name: "downloaded exceeds size",
			in: progressInput{PutioStatus: "DOWNLOADING", PutioPercentDone: 99,
				PutioSize: size, PutioDownloaded: size + 5_000_000_000},
			wantPct: 0.5, wantStatus: trStatusDownload,
		},
		{
			name: "downloaded negative is ignored",
			in: progressInput{PutioStatus: "DOWNLOADING", PutioPercentDone: 30,
				PutioSize: size, PutioDownloaded: -1},
			wantPct: 0.15, wantStatus: trStatusDownload,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateProgress(tt.in)
			if math.Abs(got.PercentDone-tt.wantPct) > 1e-9 {
				t.Errorf("PercentDone = %f, want %f", got.PercentDone, tt.wantPct)
			}
			if got.Status != tt.wantStatus {
				t.Errorf("Status = %d, want %d", got.Status, tt.wantStatus)
			}
			assertFieldsAgree(t, tt.in.PutioSize, got)
		})
	}
}

// TestUnknownSizeIsNotReportedComplete covers the moment before put.io has
// resolved a magnet's metadata, when size is still 0.
//
// deriveLeftUntilDone returns 0 for an unknown size, which on its own reads as
// "nothing left to do". The status is what stops an *arr acting on that, so
// it is what this asserts. (Only a Processed transfer is ever removable.)
func TestUnknownSizeIsNotReportedComplete(t *testing.T) {
	got := calculateProgress(progressInput{
		PutioStatus: "IN_QUEUE", PutioPercentDone: 0, PutioSize: 0, PutioDownloaded: 0,
	})

	if got.Status == trStatusSeed || got.Status == trStatusStopped {
		t.Errorf("Status = %d; an *arr may treat seeding/stopped as ready to import",
			got.Status)
	}
	if got.PercentDone != 0 {
		t.Errorf("PercentDone = %f, want 0", got.PercentDone)
	}
}

// TestInstantCachedTransferLifecycle walks the whole path of a transfer put.io
// already had, where the fetch phase never really happens. Progress must step
// to the boundary and climb from there, never regressing and never overshooting.
func TestInstantCachedTransferLifecycle(t *testing.T) {
	const (
		torrent = int64(8_000_000_000)
		local   = int64(7_800_000_000)
	)

	steps := []struct {
		name string
		in   progressInput
	}{
		{"queued, size unknown", progressInput{
			PutioStatus: "IN_QUEUE", PutioSize: 0}},
		{"metadata resolved", progressInput{
			PutioStatus: "IN_QUEUE", PutioSize: int(torrent)}},
		{"instantly complete", progressInput{
			PutioStatus: "COMPLETED", PutioPercentDone: 100,
			PutioSize: int(torrent), PutioDownloaded: torrent}},
		{"local download starts", progressInput{
			PutioStatus: "COMPLETED", PutioPercentDone: 100,
			PutioSize: int(torrent), PutioDownloaded: torrent,
			TransferCtx: newTestTransferCtx(download.TransferLifecycleDownloading, 1, local, 0)}},
		{"local halfway", progressInput{
			PutioStatus: "COMPLETED", PutioPercentDone: 100,
			PutioSize: int(torrent), PutioDownloaded: torrent,
			TransferCtx: newTestTransferCtx(download.TransferLifecycleDownloading, 1, local, local/2)}},
		{"local done", progressInput{
			PutioStatus: "SEEDING", PutioPercentDone: 100,
			PutioSize: int(torrent), PutioDownloaded: 0, // put.io stopped counting
			TransferCtx: newTestTransferCtx(download.TransferLifecycleCompleted, 1, local, local)}},
		{"processed", progressInput{
			PutioStatus: "SEEDING", PutioPercentDone: 100,
			PutioSize: int(torrent), PutioDownloaded: 0,
			TransferCtx: newTestTransferCtx(download.TransferLifecycleProcessed, 1, local, local)}},
	}

	last := -1.0
	for i, s := range steps {
		got := calculateProgress(s.in)
		if got.PercentDone < last-1e-9 {
			t.Fatalf("step %d (%s): progress went backwards, %.4f -> %.4f",
				i, s.name, last, got.PercentDone)
		}
		if got.PercentDone > 1.0 {
			t.Fatalf("step %d (%s): PercentDone %.4f exceeds 1.0", i, s.name, got.PercentDone)
		}
		if s.in.PutioSize > 0 {
			assertFieldsAgree(t, s.in.PutioSize, got)
		}
		last = got.PercentDone
	}

	if last != 1.0 {
		t.Errorf("final PercentDone = %f, want 1.0", last)
	}
}

func TestFetchPhaseNeverReportsSeeding(t *testing.T) {
	for _, status := range []string{"IN_QUEUE", "DOWNLOADING", "COMPLETING", "COMPLETED", "SEEDING", "ERROR", "WAITING", ""} {
		for _, pct := range []int{0, 50, 100} {
			got := calculateProgress(progressInput{
				PutioPercentDone: pct,
				PutioStatus:      status,
				PutioSize:        1000,
			})
			if got.Status == trStatusSeed {
				t.Errorf("put.io status %q at %d%%: reported seeding during the fetch phase", status, pct)
			}
			if got.PercentDone > fetchPhaseShare {
				t.Errorf("put.io status %q at %d%%: PercentDone %.4f exceeds the phase boundary %.2f",
					status, pct, got.PercentDone, fetchPhaseShare)
			}
		}
	}
}

// TestParkedTransfersAreNotReportedAsDownloading is the regression test for a
// live near-miss on 2026-08-28.
//
// While put.io was COMPLETING a 30 GB torrent -- it had every byte and was
// assembling them server-side -- reported progress was frozen at the phase
// boundary, because no bytes were arriving. Decluttarr derives a speed from
// how the reported byte count moves, read 0 KB/s every window, and reached
// 4 of 12 strikes. At 12 it removes AND blocklists, which would have thrown
// away nearly seven hours of legitimate fetching.
//
// The fix is to report the truth rather than fake progress: a parked transfer
// is download-waiting, not downloading, and Decluttarr's remove_slow skips any
// item that is not "downloading".
func TestParkedTransfersAreNotReportedAsDownloading(t *testing.T) {
	parked := []string{
		"IN_QUEUE",           // not started
		"WAITING",            // not started
		"PREPARING_DOWNLOAD", // resolving the magnet
		"COMPLETING",         // put.io assembling, THE live case
		"COMPLETED",          // handover: done, local not started
		"SEEDING",            // handover
	}
	for _, status := range parked {
		got := calculateProgress(progressInput{
			PutioStatus: status, PutioPercentDone: 100,
			PutioSize: 31_591_235_149, PutioDownloaded: 31_591_235_149,
		})
		if got.Status == trStatusDownload {
			t.Errorf("put.io %q reported as downloading; progress is frozen in this "+
				"state, so a watchdog deriving speed from the byte count will "+
				"strike a healthy transfer", status)
		}
		if got.Status == trStatusSeed {
			t.Errorf("put.io %q reported as seeding; an *arr may try to import", status)
		}
	}

	// The one state where bytes really are arriving must still say so, or a
	// genuinely dead swarm would never be struck.
	got := calculateProgress(progressInput{
		PutioStatus: "DOWNLOADING", PutioPercentDone: 40,
		PutioSize: 1000, PutioDownloaded: 400,
	})
	if got.Status != trStatusDownload {
		t.Errorf("an actively fetching transfer = %d, want downloading; a real "+
			"stall must still be strikeable", got.Status)
	}
}

func TestDeriveLeftUntilDone(t *testing.T) {
	tests := []struct {
		name        string
		totalSize   int64
		percentDone float64
		want        int64
	}{
		{"zero size", 0, 0.5, 0},
		{"negative size", -100, 0.5, 0},
		{"complete", 1000, 1.0, 0},
		{"over-complete", 1000, 1.5, 0},
		{"negative percent", 1000, -0.5, 1000},
		{"half", 1000, 0.5, 500},
		{"rounds to nearest", 1000, 0.3335, 667},
		{"nothing done", 1000, 0.0, 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveLeftUntilDone(tt.totalSize, tt.percentDone); got != tt.want {
				t.Errorf("deriveLeftUntilDone(%d, %f) = %d, want %d",
					tt.totalSize, tt.percentDone, got, tt.want)
			}
		})
	}
}

func TestClampFraction(t *testing.T) {
	tests := []struct {
		in, want float64
	}{
		{-1, 0}, {0, 0}, {0.5, 0.5}, {1, 1}, {1.5, 1},
		{math.NaN(), 0}, {math.Inf(1), 1}, {math.Inf(-1), 0},
	}
	for _, tt := range tests {
		if got := clampFraction(tt.in); got != tt.want {
			t.Errorf("clampFraction(%v) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// TestRolledBackAttemptNeverLowersReportedProgress: a failed attempt rolls its
// bytes back until the retry resumes, which can take minutes. What the *arr is
// told must hold still meanwhile, not fall back and rise again: Decluttarr
// reads a fall as a negative speed and strikes a healthy download.
func TestRolledBackAttemptNeverLowersReportedProgress(t *testing.T) {
	ctx := download.NewTransferContext(1, 1, download.TransferLifecycleDownloading)
	ctx.SetTotalSize(1000)
	ctx.AddDownloadedBytes(600)
	ctx.MarkProgress(time.Now())
	in := progressInput{PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 1000, TransferCtx: ctx}

	before := calculateProgress(in)
	ctx.AddDownloadedBytes(-600) // the attempt failed and rolled back
	during := calculateProgress(in)
	ctx.AddDownloadedBytes(650) // the retry resumed and moved on
	after := calculateProgress(in)

	if during.PercentDone < before.PercentDone || during.LeftUntilDone > before.LeftUntilDone {
		t.Errorf("reported progress fell during the retry: %+v -> %+v", before, during)
	}
	if after.PercentDone <= during.PercentDone {
		t.Errorf("reported progress did not move on after the retry: %+v -> %+v", during, after)
	}
}
