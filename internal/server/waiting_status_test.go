package server

import (
	"testing"

	"github.com/elsbrock/plundrio/internal/download"
)

// The Gorge, 2026-08-30: put.io held every byte, the transfer context
// existed, but the worker pool was busy so nothing had started. plundrio
// reported "downloading" with a frozen byte count -- which is precisely
// what Decluttarr's remove_slow strikes, since it derives speed from how
// (size - sizeleft) moves and skips anything not marked "downloading".
func TestQueuedLocalDownloadReportsWaiting(t *testing.T) {
	ctx := download.NewTransferContext(1, 2, download.TransferLifecycleDownloading)

	got := calculateProgress(progressInput{
		PutioStatus:      "COMPLETED",
		PutioPercentDone: 100,
		PutioSize:        23_000_000_000,
		PutioDownloaded:  23_000_000_000,
		TransferCtx:      ctx,
	})
	if got.Status != trStatusDownloadWaiting {
		t.Errorf("a queued local download reported status %d (%s), want %d (download-waiting)",
			got.Status, TransmissionStatusName(got.Status), trStatusDownloadWaiting)
	}
}
