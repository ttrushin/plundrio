package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/elsbrock/go-putio"
	"github.com/elsbrock/plundrio/internal/download"
)

// A restart finds some of a pack's files already on disk and counts them,
// but no byte has crossed the wire in this context, and the rest may wait
// hours for a worker. Reporting "downloading" with a frozen byte count is
// what Decluttarr's remove_slow strikes.
func TestFilesAlreadyOnDiskAreNotProgress(t *testing.T) {
	ctx := download.NewTransferContext(1, 6, download.TransferLifecycleDownloading)
	ctx.SetTotalSize(6000)
	ctx.AddDownloadedBytes(4000) // found on disk, never downloaded here

	got := calculateProgress(progressInput{
		PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 6000, TransferCtx: ctx,
	})
	if got.Status != trStatusDownloadWaiting {
		t.Errorf("status = %d, want %d (download-waiting) until a byte arrives", got.Status, trStatusDownloadWaiting)
	}

	ctx.MarkProgress(time.Now())
	got = calculateProgress(progressInput{
		PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 6000, TransferCtx: ctx,
	})
	if got.Status != trStatusDownload {
		t.Errorf("status = %d after bytes arrived, want %d (downloading)", got.Status, trStatusDownload)
	}
}

// A transfer whose very last write failed has a peak count equal to its size.
// Stopped, nothing left and no error is what Radarr and Sonarr import as
// complete, so a failed transfer must never look like that.
func TestFailedTransferNeverLooksComplete(t *testing.T) {
	for _, state := range []download.TransferLifecycleState{
		download.TransferLifecycleFailed,
		download.TransferLifecycleCancelled,
	} {
		ctx := download.NewTransferContext(7, 1, state)
		ctx.SetTotalSize(1000)
		ctx.AddDownloadedBytes(1000)
		ctx.AddDownloadedBytes(-1000) // the failed attempt rolled back; the peak stays

		got := calculateProgress(progressInput{
			PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 1000, TransferCtx: ctx,
		})
		if got.LeftUntilDone < 1 || got.PercentDone >= 1 {
			t.Errorf("%s: left=%d pct=%.4f; a failed transfer reads as complete", state, got.LeftUntilDone, got.PercentDone)
		}
		assertFieldsAgree(t, 1000, got)

		tr := getTorrent(t, serverWithContext(t, ctx))
		if tr["errorString"] == "" || tr["error"] != trErrorLocal {
			t.Errorf("%s: error=%v errorString=%q; the *arr must see a warning", state, tr["error"], tr["errorString"])
		}
		if tr["isFinished"] != false {
			t.Errorf("%s: isFinished = %v", state, tr["isFinished"])
		}
	}
}

// A failed transfer that is processed again starts a new context without the
// old count. What the *arr is shown must not fall back while it waits.
func TestRetriedTransferNeverFallsBack(t *testing.T) {
	first := download.NewTransferContext(7, 1, download.TransferLifecycleDownloading)
	first.SetTotalSize(1000)
	first.AddDownloadedBytes(900)
	first.MarkProgress(time.Now())
	s := serverWithContext(t, first)
	before := getTorrent(t, s)["percentDone"].(float64)

	retry := download.NewTransferContext(7, 1, download.TransferLifecycleDownloading)
	retry.SetTotalSize(1000)
	retry.AddDownloadedBytes(100) // the retry could not resume and starts over
	retry.MarkProgress(time.Now())
	s.dlService.(*torrentAddDownloadService).contexts[7] = retry
	after := getTorrent(t, s)
	if got := after["percentDone"].(float64); got < before {
		t.Errorf("percentDone fell from %.4f to %.4f on retry", before, got)
	}
	if left := after["leftUntilDone"].(int64); left > 1000-int64(before*1000)+1 {
		t.Errorf("leftUntilDone %d disagrees with the held %.4f", left, before)
	}
	// A held figure is not movement: reported downloading with a frozen byte
	// count is what Decluttarr strikes.
	if after["status"] != trStatusDownloadWaiting {
		t.Errorf("status = %v while held above the real count, want %d", after["status"], trStatusDownloadWaiting)
	}

	// The retry fails before a single byte: stopped, but not lower either,
	// and still never complete.
	failed := download.NewTransferContext(7, 1, download.TransferLifecycleFailed)
	failed.SetTotalSize(1000)
	s.dlService.(*torrentAddDownloadService).contexts[7] = failed
	got := getTorrent(t, s)
	if pct := got["percentDone"].(float64); pct < before || pct >= 1 {
		t.Errorf("failed retry percentDone = %.4f, want at least %.4f and below 1", pct, before)
	}
	if left := got["leftUntilDone"].(int64); left < 1 {
		t.Errorf("failed retry leftUntilDone = %d, want at least 1", left)
	}
}

// A download whose bytes stopped arriving more than StallAfter ago is told
// download-waiting: a frozen count reported as downloading is what
// Decluttarr's remove_slow strikes.
func TestNoBytesForAWhileIsWaiting(t *testing.T) {
	ctx := download.NewTransferContext(1, 1, download.TransferLifecycleDownloading)
	ctx.SetTotalSize(1000)
	ctx.AddDownloadedBytes(400)
	ctx.MarkProgress(time.Now().Add(-2 * download.StallAfter))

	got := calculateProgress(progressInput{
		PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 1000, TransferCtx: ctx,
	})
	if got.Status != trStatusDownloadWaiting {
		t.Errorf("status = %d after 2x StallAfter without a byte, want %d", got.Status, trStatusDownloadWaiting)
	}
}

// An ETA already in the past belongs to a download that has stopped; its
// speed must not keep being reported.
func TestPastETADoesNotCarryItsSpeed(t *testing.T) {
	ctx := download.NewTransferContext(7, 1, download.TransferLifecycleDownloading)
	ctx.SetTotalSize(1000)
	ctx.AddDownloadedBytes(500)
	ctx.MarkProgress(time.Now())
	ctx.SetLocalProgress(123456, time.Now().Add(-time.Minute))

	s := serverWithContext(t, ctx)
	s.dlService.(*torrentAddDownloadService).transfers[0] = &putio.Transfer{
		ID: 7, Hash: "abc", Name: "test-show", Status: "COMPLETED", PercentDone: 100, Size: 1000,
	}
	tr := getTorrent(t, s)
	if tr["rateDownload"] == 123456 {
		t.Error("a stale local speed was reported to the *arr")
	}
}

// One file of a pack is rolled back for a retry while a sibling downloads.
// The reported figure is the peak, which the sibling's bytes do not move
// until they pass it, so the transfer is waiting, not downloading.
func TestPeakAboveCurrentCountIsWaiting(t *testing.T) {
	ctx := download.NewTransferContext(1, 2, download.TransferLifecycleDownloading)
	ctx.SetTotalSize(2000)
	ctx.AddDownloadedBytes(1500)
	ctx.AddDownloadedBytes(-800) // file A rolled back for a retry
	ctx.AddDownloadedBytes(100)  // file B goes on
	ctx.MarkProgress(time.Now())

	got := calculateProgress(progressInput{
		PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 2000, TransferCtx: ctx,
	})
	if got.Status != trStatusDownloadWaiting {
		t.Errorf("status = %d while the figure is held at the peak, want %d", got.Status, trStatusDownloadWaiting)
	}

	ctx.AddDownloadedBytes(800) // past the peak again
	got = calculateProgress(progressInput{
		PutioPercentDone: 100, PutioStatus: "COMPLETED", PutioSize: 2000, TransferCtx: ctx,
	})
	if got.Status != trStatusDownload {
		t.Errorf("status = %d once bytes pass the peak, want %d", got.Status, trStatusDownload)
	}
}

// The held figures are per transfer and must not outlive it.
func TestReportedHighIsForgotten(t *testing.T) {
	ctx := download.NewTransferContext(7, 1, download.TransferLifecycleDownloading)
	ctx.SetTotalSize(1000)
	ctx.AddDownloadedBytes(300)
	ctx.MarkProgress(time.Now())
	s := serverWithContext(t, ctx)
	getTorrent(t, s)
	if _, ok := s.reportedHigh.Load(int64(7)); !ok {
		t.Fatal("no held figure was recorded; the test would prove nothing")
	}

	s.dlService.(*torrentAddDownloadService).transfers = []*putio.Transfer{
		{ID: 8, Hash: "other", Name: "other", Status: "DOWNLOADING", PercentDone: 10, Size: 1000},
	}
	if _, err := s.handleTorrentGet(context.Background(), json.RawMessage(`{"fields":["status"]}`)); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.reportedHigh.Load(int64(7)); ok {
		t.Error("the held figure of a transfer no longer listed was kept")
	}
}

// A pack's file fails while its sibling finishes, so the failed transfer's
// own peak passes the last in-progress figure. The retry, with a new context
// that counts only the finished sibling, must not fall below what the
// failure showed, nor read as complete.
func TestRetryAfterFailureNeverFallsBelowTheFailure(t *testing.T) {
	downloading := download.NewTransferContext(7, 2, download.TransferLifecycleDownloading)
	downloading.SetTotalSize(1000)
	downloading.AddDownloadedBytes(500)
	downloading.MarkProgress(time.Now())
	s := serverWithContext(t, downloading)
	getTorrent(t, s)

	failed := download.NewTransferContext(7, 2, download.TransferLifecycleFailed)
	failed.SetTotalSize(1000)
	failed.AddDownloadedBytes(950)
	s.dlService.(*torrentAddDownloadService).contexts[7] = failed
	atFailure := getTorrent(t, s)["percentDone"].(float64)

	retry := download.NewTransferContext(7, 2, download.TransferLifecycleDownloading)
	retry.SetTotalSize(1000)
	retry.AddDownloadedBytes(500) // only the finished sibling counts again
	s.dlService.(*torrentAddDownloadService).contexts[7] = retry
	got := getTorrent(t, s)
	if pct := got["percentDone"].(float64); pct < atFailure || pct >= 1 {
		t.Errorf("retry percentDone = %.4f, want at least the failure's %.4f and below 1", pct, atFailure)
	}
	if got["status"] != trStatusDownloadWaiting {
		t.Errorf("status = %v while held, want %d", got["status"], trStatusDownloadWaiting)
	}
}
