package download

import (
	"sync"
	"time"
)

// downloadJob represents a single download task
type downloadJob struct {
	FileID     int64
	Name       string
	TransferID int64 // Parent transfer ID for group tracking
}

// DownloadState tracks the progress of a file download
type DownloadState struct {
	TransferID   int64
	FileID       int64
	Name         string
	Progress     float64
	ETA          time.Time
	LastProgress time.Time
	StartTime    time.Time

	// rate measures the CURRENT download speed over a sliding window. Each
	// attempt seeds it with whatever grab already has on disk, so a resumed
	// prefix is never counted as throughput. See rate.go.
	rate *rateWindow

	// Mutex to protect access to downloaded bytes counter
	mu         sync.Mutex
	downloaded int64
}

// newDownloadState creates a DownloadState ready to track one file.
func newDownloadState(transferID, fileID int64, name string) *DownloadState {
	return &DownloadState{
		TransferID: transferID,
		FileID:     fileID,
		Name:       name,
		StartTime:  time.Now(),
		rate:       newRateWindow(),
	}
}

// TransferLifecycleState represents the possible states of a transfer
type TransferLifecycleState int32

const (
	TransferLifecycleInitial TransferLifecycleState = iota
	TransferLifecycleDownloading
	TransferLifecycleCompleted
	TransferLifecycleFailed
	TransferLifecycleCancelled
	TransferLifecycleProcessed   // Transfer has been processed locally and can be shown as 100% complete
	TransferLifecycleNeedsReview // Source unavailable without local completion evidence; operator resolution required
)

// String returns a string representation of the transfer state
func (s TransferLifecycleState) String() string {
	switch s {
	case TransferLifecycleInitial:
		return "Initial"
	case TransferLifecycleDownloading:
		return "Downloading"
	case TransferLifecycleCompleted:
		return "Completed"
	case TransferLifecycleFailed:
		return "Failed"
	case TransferLifecycleCancelled:
		return "Cancelled"
	case TransferLifecycleProcessed:
		return "Processed"
	case TransferLifecycleNeedsReview:
		return "NeedsReview"
	default:
		return "Unknown"
	}
}

// TransferContext tracks the complete state of a transfer.
// Write-once fields (ID, Name, FileID, TotalFiles) are safe to read without locking.
// All mutable fields are unexported and accessed through thread-safe methods.
type TransferContext struct {
	ID         int64
	Name       string
	FileID     int64
	TotalFiles int32

	// Mutable fields — access only via methods or under mu from same package.
	completedFiles int32
	failedFiles    int32
	totalSize      int64   // Total size of all files in bytes
	downloadedSize int64   // Total downloaded bytes
	localSpeed     float64 // Current local download speed in bytes/sec
	localETA       time.Time
	// peakDownloaded is the most downloadedSize has ever been. A failed
	// attempt rolls its bytes back (see rollbackAttemptBytes) and the retry
	// adds them again once grab resumes, so downloadedSize can dip for the
	// length of a retry delay. What the *arr is told must never go
	// backwards, so the RPC layer reports this instead. See
	// GetReportedDownloaded.
	peakDownloaded int64
	// lastProgressAt is when bytes last actually arrived over the wire. A
	// zero speed alone cannot tell "stalled" from "just started", because the
	// rate window needs a moment of history before it can report anything.
	lastProgressAt time.Time
	// workers is how many of this transfer's files a worker is downloading
	// right now, and retriesPending how many failed files wait out a retry
	// delay. Either makes silence a stall; a transfer whose files only wait
	// in the queue is not stalled. silentSince is when a worker first took a
	// file after the last byte arrived, and survives the attempts and retry
	// rounds of a download that keeps hanging, so a persistent hang reads
	// stalled for as long as it lasts rather than for a minute per attempt.
	workers        int32
	retriesPending int32
	silentSince    time.Time
	state          TransferLifecycleState
	err            error
	review         *transferReview // original identity retained if durable publication fails
	mu             sync.RWMutex
}

// NewTransferContext creates a TransferContext for use in tests or cross-package setup.
func NewTransferContext(id int64, totalFiles int32, state TransferLifecycleState) *TransferContext {
	return &TransferContext{
		ID:         id,
		TotalFiles: totalFiles,
		state:      state,
	}
}

// AddDownloadedBytes atomically adds delta to the downloaded byte count.
//
// It does NOT mark progress: a retry re-adds the bytes a failed attempt
// rolled back, and those did not arrive now. Callers that saw bytes arrive
// over the wire call MarkProgress as well.
func (tc *TransferContext) AddDownloadedBytes(delta int64) {
	tc.mu.Lock()
	tc.downloadedSize += delta
	if tc.downloadedSize > tc.peakDownloaded {
		tc.peakDownloaded = tc.downloadedSize
	}
	tc.mu.Unlock()
}

// MarkProgress records that bytes arrived over the wire at the given time.
func (tc *TransferContext) MarkProgress(at time.Time) {
	tc.mu.Lock()
	if at.After(tc.lastProgressAt) {
		tc.lastProgressAt = at
	}
	tc.silentSince = time.Time{}
	tc.mu.Unlock()
}

// GetLastProgress returns when bytes last arrived, or the zero time if none
// ever have.
func (tc *TransferContext) GetLastProgress() time.Time {
	tc.mu.RLock()
	t := tc.lastProgressAt
	tc.mu.RUnlock()
	return t
}

// GetReportedDownloaded returns the byte count to report to a Transmission
// client: the most this transfer has ever had on disk at once.
//
// GetProgress returns the exact current count, which a failed attempt
// briefly lowers. Radarr and Sonarr show progress from the byte fields, and
// Decluttarr derives a speed from how they move between polls, so a dip
// reads as a large negative rate and earns a healthy download a slowness
// strike. Reporting the peak keeps the reported view monotonic.
func (tc *TransferContext) GetReportedDownloaded() int64 {
	tc.mu.RLock()
	v := tc.peakDownloaded
	tc.mu.RUnlock()
	return v
}

// BeginFile records that a worker started downloading one of this
// transfer's files. Pair every call with EndFile.
func (tc *TransferContext) BeginFile(at time.Time) {
	tc.mu.Lock()
	if tc.silentSince.IsZero() {
		tc.silentSince = at
	}
	tc.workers++
	tc.mu.Unlock()
}

// RetryScheduled records that a failed file waits out a retry delay, and
// RetryDone that the wait is over. Pair every call.
func (tc *TransferContext) RetryScheduled() {
	tc.mu.Lock()
	tc.retriesPending++
	tc.mu.Unlock()
}

// RetryDone ends a wait RetryScheduled started.
func (tc *TransferContext) RetryDone() {
	tc.mu.Lock()
	if tc.retriesPending > 0 {
		tc.retriesPending--
	}
	tc.mu.Unlock()
}

// EndFile records that a worker stopped downloading one of this transfer's
// files, however the attempt ended.
func (tc *TransferContext) EndFile() {
	tc.mu.Lock()
	if tc.workers > 0 {
		tc.workers--
	}
	tc.mu.Unlock()
}

// IsStalled reports whether a worker is downloading one of this transfer's
// files, or one waits out a retry delay, and no byte has arrived for longer
// than StallAfter since a worker first took a file after the last byte.
//
// Deliberately NOT "speed == 0": the sliding rate window reports zero for the
// first moments of every download, before it has enough history to measure, so
// a speed test alone would flag every healthy download the instant it started.
// And deliberately not "no bytes lately" alone: a transfer whose files wait in
// the queue for a free worker is waiting, not stalled, and calling it stalled
// raises an alarm for an ordinary wait.
func (tc *TransferContext) IsStalled() bool {
	tc.mu.RLock()
	defer tc.mu.RUnlock()

	if tc.state != TransferLifecycleDownloading || (tc.workers == 0 && tc.retriesPending == 0) {
		return false
	}
	if tc.totalSize > 0 && tc.downloadedSize >= tc.totalSize {
		return false
	}
	since := tc.silentSince
	if tc.lastProgressAt.After(since) {
		since = tc.lastProgressAt
	}
	return !since.IsZero() && time.Since(since) > StallAfter
}

// SetLocalProgress sets the local download speed and ETA under one lock.
func (tc *TransferContext) SetLocalProgress(speed float64, eta time.Time) {
	tc.mu.Lock()
	tc.localSpeed = speed
	tc.localETA = eta
	tc.mu.Unlock()
}

// SetTotalSize sets the total transfer size in bytes.
func (tc *TransferContext) SetTotalSize(size int64) {
	tc.mu.Lock()
	tc.totalSize = size
	tc.mu.Unlock()
}

// GetProgress returns a snapshot of download progress counters.
func (tc *TransferContext) GetProgress() (downloadedSize, totalSize int64, completedFiles, failedFiles int32) {
	tc.mu.RLock()
	downloadedSize = tc.downloadedSize
	totalSize = tc.totalSize
	completedFiles = tc.completedFiles
	failedFiles = tc.failedFiles
	tc.mu.RUnlock()
	return
}

// GetLocalProgress returns the current local download speed and ETA.
func (tc *TransferContext) GetLocalProgress() (speed float64, eta time.Time) {
	tc.mu.RLock()
	speed = tc.localSpeed
	eta = tc.localETA
	tc.mu.RUnlock()
	return
}

// GetState returns the current lifecycle state.
func (tc *TransferContext) GetState() TransferLifecycleState {
	tc.mu.RLock()
	s := tc.state
	tc.mu.RUnlock()
	return s
}

// GetError returns the current error, if any.
func (tc *TransferContext) GetError() error {
	tc.mu.RLock()
	e := tc.err
	tc.mu.RUnlock()
	return e
}
