package server

import (
	"math"
	"time"

	"github.com/elsbrock/plundrio/internal/download"
)

// Transmission status constants
const (
	trStatusStopped         = 0
	trStatusDownloadWaiting = 3
	trStatusDownload        = 4
	trStatusSeed            = 6
)

// fetchPhaseShare is the fraction of the reported progress scale allotted to
// put.io fetching the torrent from the swarm. The remainder belongs to the
// local download from put.io to disk.
//
// Changing this is safe — every reported field is derived from it — but read
// the consistency rule on calculateProgress before you do.
const fetchPhaseShare = 0.5

// progressInput holds the data needed to calculate transfer progress.
type progressInput struct {
	// Put.io side
	PutioPercentDone int    // 0-100, INTEGER — see fetchFractionOf
	PutioStatus      string // e.g. "DOWNLOADING", "COMPLETED", "SEEDING"
	PutioSize        int    // total torrent size in bytes
	PutioDownloaded  int64  // exact bytes put.io has fetched from the swarm

	// Local side (nil when no transfer context exists)
	TransferCtx *download.TransferContext
}

// progressResult contains the calculated progress values.
type progressResult struct {
	PercentDone   float64   // 0.0-1.0
	Status        int       // Transmission status code
	LeftUntilDone int64     // bytes remaining, DERIVED from PercentDone
	LocalETA      time.Time // local ETA override (zero if not applicable)
	LocalSpeed    float64   // local download speed override in bytes/sec (0 if not applicable)
}

// calculateProgress computes the combined progress for a transfer.
//
// A put.io-backed transfer runs in two sequential phases, but a Transmission
// client can only see one number, so we map both onto a single scale:
//
//	0-50%    put.io fetching the torrent from the swarm
//	50-100%  plundrio downloading the file(s) from put.io to local disk
//
// # The consistency rule
//
// PercentDone and LeftUntilDone MUST be derived from the same fraction.
// LeftUntilDone is produced by deriveLeftUntilDone and is a synthetic byte
// count, not the real number of bytes still to arrive. That is deliberate.
//
// It matters because different consumers read different fields. Radarr and
// Sonarr compute queue progress from (size - sizeleft) — the byte fields —
// and ignore percentDone entirely. Decluttarr then derives a download speed
// from how (size - sizeleft) moves between polls. So a disagreement between
// the two fields is invisible in plundrio's own logs and surfaces as nonsense
// two systems downstream.
//
// # What went wrong before 2026-08-28
//
// The 50/50 split was applied to PercentDone only, while LeftUntilDone
// reported real local bytes. Two bugs followed:
//
//  1. The split was cosmetic. Radarr showed the byte-derived number, so a
//     transfer at a true 73.5% displayed as 47.5%.
//
//  2. Worse, the "put.io finished, local download not started yet" case
//     returned PercentDone 1.0 with LeftUntilDone 0. Radarr showed 100% and
//     eta 00:00:00, then fell back to ~12% once the local phase began.
//     Because Decluttarr reads the delta of (size - sizeleft), that backwards
//     jump registered as a large NEGATIVE rate, counted as "slow", and earned
//     a healthy transfer a remove_slow strike. Observed live on Mission:
//     Impossible - Dead Reckoning, 2026-08-28.
//
// If you change how either field is produced, change both, here, together,
// and extend TestProgressNeverGoesBackwards.
func calculateProgress(in progressInput) progressResult {
	// A transfer held for review has lost its put.io source with no proof the
	// local copy is complete. Report it stopped, never done, with the same
	// values applyReviewStatus gives torrent-get. Unknown size still needs a
	// positive sentinel: zero bytes left signals done.
	if in.TransferCtx != nil && in.TransferCtx.GetState() == download.TransferLifecycleNeedsReview {
		return progressResult{PercentDone: 0.5, Status: trStatusStopped, LeftUntilDone: max(int64(in.PutioSize), 1)}
	}

	// A context exists once the download manager has picked the transfer up,
	// which only happens after put.io reports COMPLETED or SEEDING.
	//
	// NOTE the absence of a TotalFiles > 0 check. Several paths build a context
	// with ZERO files: a transfer restored after a restart, one whose put.io
	// file list came back empty (Failed), and the reservation made while the
	// file list is fetched. Gating on the file count sent those down the
	// fetch-phase branch, so plundrio's own UI showed one state while Radarr
	// was told "downloading, 50%" — the exact kind of divergence this file
	// exists to prevent. The lifecycle state is authoritative whatever the
	// file count says.
	if in.TransferCtx != nil {
		return calculateProgressWithContext(in)
	}
	return calculateProgressFetchPhase(in)
}

// calculateProgressFetchPhase handles a transfer put.io is still fetching, or
// has fetched but the download manager has not picked up yet.
func calculateProgressFetchPhase(in progressInput) progressResult {
	fetchFraction := fetchFractionOf(in)
	percentDone := fetchFraction * fetchPhaseShare

	return progressResult{
		PercentDone:   percentDone,
		Status:        fetchPhaseStatus(in.PutioStatus),
		LeftUntilDone: deriveLeftUntilDone(int64(in.PutioSize), percentDone),
	}
}

// calculateProgressWithContext handles a transfer the download manager is
// actively tracking, i.e. the local download phase.
func calculateProgressWithContext(in progressInput) progressResult {
	ctx := in.TransferCtx

	_, totalSize, completedFiles, _ := ctx.GetProgress()
	// The peak, not the current count: a failed attempt rolls its bytes back
	// until the retry resumes, and reported progress must never go backwards.
	downloadedSize := ctx.GetReportedDownloaded()
	totalFiles := ctx.TotalFiles // write-once, safe without lock
	state := ctx.GetState()
	localSpeed, localETA := ctx.GetLocalProgress()

	// Prefer bytes; fall back to file counts when sizes are unknown.
	var localFraction float64
	switch {
	case totalSize > 0:
		localFraction = float64(downloadedSize) / float64(totalSize)
	case totalFiles > 0:
		localFraction = float64(completedFiles) / float64(totalFiles)
	}
	localFraction = clampFraction(localFraction)

	percentDone := fetchFractionOf(in)*fetchPhaseShare + localFraction*(1-fetchPhaseShare)

	var status int

	switch state {
	case download.TransferLifecycleProcessed:
		// Local download finished and the put.io source has been cleaned up.
		// torrent-get also tells the *arr the seeding goal is met (see
		// removableByArr), so it imports the item and sends a torrent-remove.
		percentDone = 1.0
		status = trStatusSeed

	case download.TransferLifecycleCompleted:
		// Every file is on disk; the cleanup hooks (deleting the put.io
		// source) are still running. The files are complete and safe to
		// import, so report done rather than leaving the *arr to guess. It
		// is not yet removable: only Processed is.
		percentDone = 1.0
		status = trStatusSeed

	case download.TransferLifecycleFailed, download.TransferLifecycleCancelled:
		// Stopped with zero bytes left reads as complete to Radarr and
		// Sonarr, and the peak count can reach the full size when the very
		// last write fails. Keep at least one byte outstanding; torrent-get
		// also sets an error string, so the *arr shows a warning instead of
		// importing.
		status = trStatusStopped
		if size := int64(in.PutioSize); size > 0 {
			percentDone = math.Min(percentDone, 1-1/float64(size))
		} else {
			percentDone = math.Min(percentDone, fetchPhaseShare)
		}

	default:
		// "Report downloading only when bytes are actually moving toward
		// us" -- the same principle fetchPhaseStatus already applies to the
		// put.io side, now applied to the local side too.
		//
		// A transfer whose context exists but has no worker yet sits at zero
		// bytes and zero speed while the pool is busy. Reporting
		// "downloading" with a frozen byte count is what Decluttarr's
		// remove_slow strikes: it derives speed from how (size - sizeleft)
		// moves, and skips anything whose status is not "downloading".
		// The Gorge sat exactly like this on 2026-08-30 -- 0.0%, 0.0 MB/s,
		// arr=downloading -- with put.io holding every byte.
		//
		// This covers a mid-file pause as well, deliberately. Once put.io
		// has the file, nothing the *arr can do makes it arrive sooner, so
		// a slowness strike is never the right answer.
		// The test is "have bytes arrived recently", not "is the speed
		// zero right now" -- an instantaneous zero between progress samples
		// is normal on a healthy download and must not flap the status.
		// A context that has never had a byte arrive over the wire has a
		// zero timestamp, WHATEVER its byte count: files found already on
		// disk after a restart count toward the total, but they did not
		// arrive, and the rest of the transfer may sit behind a busy pool
		// for hours.
		//
		// The same holds while the reported figure is the peak rather than
		// the current count: a file rolled back for a retry waits, and a
		// sibling's bytes do not move the figure until they pass the peak.
		lastAt := ctx.GetLastProgress()
		current, _, _, _ := ctx.GetProgress()
		switch {
		case lastAt.IsZero():
			status = trStatusDownloadWaiting
		case time.Since(lastAt) > download.StallAfter:
			status = trStatusDownloadWaiting
		case downloadedSize > current:
			status = trStatusDownloadWaiting
		default:
			status = trStatusDownload
		}
	}

	result := progressResult{
		PercentDone:   percentDone,
		Status:        status,
		LeftUntilDone: deriveLeftUntilDone(int64(in.PutioSize), percentDone),
	}

	if !localETA.IsZero() {
		result.LocalETA = localETA
		result.LocalSpeed = localSpeed
	}

	return result
}

// fetchFractionOf returns how much of the put.io fetch phase is done, 0..1.
//
// COMPLETED and SEEDING are treated as a full fetch rather than trusting the
// numbers, so that a put.io API quirk can never drag reported progress back
// across the phase boundary once the local download has begun.
//
// # Why bytes, not percent
//
// put.io reports percent_done as an INTEGER. On a 31.6 GB torrent one percent
// is 316 MB, so a percent-derived progress bar advances in 316 MB jumps and
// sits perfectly still in between. That is not merely ugly: Decluttarr derives
// a download speed from how the reported byte count moves between polls, so a
// healthy transfer reads as ZERO KB/s for minutes at a time and then spikes.
// Measured live on 2026-08-28: put.io fetched 254 MB in 91 seconds while the
// reported byte count moved not at all.
//
// put.io also returns `downloaded` as an exact byte count in the same
// response. Preferring it makes the fetch phase advance smoothly and gives
// anything downstream a rate it can actually reason about. The integer percent
// remains the fallback for transfers where downloaded is absent or size is
// unknown.
func fetchFractionOf(in progressInput) float64 {
	if in.PutioStatus == "COMPLETED" || in.PutioStatus == "SEEDING" {
		return 1.0
	}
	if in.PutioDownloaded > 0 && in.PutioSize > 0 {
		return clampFraction(float64(in.PutioDownloaded) / float64(in.PutioSize))
	}
	return clampFraction(float64(in.PutioPercentDone) / 100.0)
}

// deriveLeftUntilDone converts a progress fraction into the byte count a
// Transmission client expects, measured against the size we report as
// totalSize.
//
// The result is synthetic: during the fetch phase no local bytes exist at all.
// Deriving it from the same fraction that produces percentDone is exactly what
// keeps the two fields consistent — see calculateProgress.
func deriveLeftUntilDone(totalSize int64, percentDone float64) int64 {
	if totalSize <= 0 || percentDone >= 1.0 {
		return 0
	}
	if percentDone < 0 {
		percentDone = 0
	}
	left := int64(math.Round(float64(totalSize) * (1.0 - percentDone)))
	if left < 0 {
		return 0
	}
	if left > totalSize {
		return totalSize
	}
	return left
}

// clampFraction bounds a 0..1 fraction. Put.io has been seen to report
// percent_done outside that range, and an unclamped value would push reported
// progress past 100% or below zero.
func clampFraction(f float64) float64 {
	if math.IsNaN(f) || f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

// fetchPhaseStatus maps put.io's transfer status to a Transmission status code
// for the fetch phase.
//
// # Report "downloading" only when bytes are actually moving toward us
//
// Everything that is not an error and not an active swarm fetch is reported as
// download-waiting, because that is the truth: the transfer is parked, not
// progressing. Three put.io states qualify, and all three matter.
//
//   - COMPLETING — put.io has all the bytes and is assembling them
//     server-side. On a 30 GB torrent this takes a long time, the swarm speed
//     collapses to a few hundred B/s, and seeders drop to zero.
//   - COMPLETED / SEEDING with no local context yet — the handover gap, where
//     put.io is done and the download manager has not picked the transfer up.
//     With a busy worker pool this can last a while.
//   - IN_QUEUE / WAITING / PREPARING_DOWNLOAD — not started.
//
// # Why this is load-bearing rather than cosmetic
//
// Reported progress is frozen throughout all three, because no bytes are
// arriving. Decluttarr derives a download speed from how the reported byte
// count moves between polls, so a frozen count reads as 0 KB/s and earns a
// strike every window. Caught live on 2026-08-28: Mission: Impossible - Dead
// Reckoning reached 4 of 12 strikes while put.io was COMPLETING, after nearly
// seven hours of legitimate fetching. At 12 it would have been removed AND
// blocklisted.
//
// Reporting download-waiting fixes this honestly rather than by faking
// progress: Decluttarr's remove_slow skips any item whose status is not
// "downloading" (_not_downloading), so a parked transfer is simply not a
// candidate for a slowness strike — which is correct, since nothing plundrio
// or the *arr can do would make put.io finish sooner.
//
// It never returns trStatusSeed: during the fetch phase the transfer is not
// complete, and an *arr that sees "seeding" may decide the item is ready to
// import. Completion is reported only from the lifecycle state, in
// calculateProgressWithContext.
func fetchPhaseStatus(status string) int {
	switch status {
	case "ERROR":
		return trStatusStopped
	case "DOWNLOADING":
		return trStatusDownload
	default:
		// IN_QUEUE, WAITING, PREPARING_DOWNLOAD, COMPLETING, COMPLETED,
		// SEEDING, and anything put.io adds later.
		return trStatusDownloadWaiting
	}
}
