package download

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// These tests pin down what the transfer context tells the RPC layer and the
// status API while a file downloads: when bytes last arrived, the current
// speed, and the byte count the *arr is shown.

// TestWireBytesMarkProgress: bytes arriving over the wire record when they
// arrived, which is what keeps a live download reported as downloading.
func TestWireBytesMarkProgress(t *testing.T) {
	const size = 1 << 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.WriteHeader(http.StatusOK)
		writeSlowly(w, size)
	}))
	defer srv.Close()

	m := newDownloadManager(t, srv.URL)
	transferCtx := startTransfer(t, m, size)

	if err := m.downloadWithRetry(newDownloadState(1, 10, "movie.mkv")); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if transferCtx.GetLastProgress().IsZero() {
		t.Error("bytes arrived but the transfer never recorded progress")
	}
	if got := transferCtx.GetReportedDownloaded(); got != size {
		t.Errorf("reported %d bytes for a %d byte file", got, size)
	}
}

// TestResumedPrefixIsNotProgress: when grab resumes a partial file, the bytes
// already on disk count toward the total but did not arrive now. Counting
// them as progress would make a dead connection look alive.
func TestResumedPrefixIsNotProgress(t *testing.T) {
	const size = 1 << 20
	const prefix = size / 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(size))
			w.WriteHeader(http.StatusOK)
			return
		}
		// Accept the resume, then send nothing at all and hang up.
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", prefix, size-1, size))
		w.Header().Set("Content-Length", strconv.Itoa(size-prefix))
		w.WriteHeader(http.StatusPartialContent)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(20 * tickInterval)
	}))
	defer srv.Close()

	m := newDownloadManager(t, srv.URL)
	transferCtx := startTransfer(t, m, size)

	target := filepath.Join(m.cfg.TargetDir, "movie.mkv")
	if err := os.WriteFile(target, make([]byte, prefix), 0o644); err != nil {
		t.Fatal(err)
	}

	state := newDownloadState(1, 10, "movie.mkv")
	if err := m.downloadFile(state); err == nil {
		t.Fatal("expected the stalled resume to fail")
	}

	downloaded, _, _, _ := transferCtx.GetProgress()
	if downloaded != prefix {
		t.Fatalf("transfer total = %d, want the resumed prefix %d; the test would prove nothing", downloaded, prefix)
	}
	if last := transferCtx.GetLastProgress(); !last.IsZero() {
		t.Errorf("the resumed prefix was recorded as progress at %v; no byte arrived", last)
	}
	if speed, _ := transferCtx.GetLocalProgress(); speed != 0 {
		t.Errorf("speed = %.0f B/s with no byte arriving; the prefix was measured as throughput", speed)
	}
}

// TestFailedAttemptKeepsReportedPeakAndClearsSpeed: rolling a failed attempt
// back lowers the exact count, but the count the *arr is shown holds, and the
// speed and ETA stop claiming a download that is not running.
func TestFailedAttemptKeepsReportedPeakAndClearsSpeed(t *testing.T) {
	const size = 1 << 20
	srv := httptest.NewServer(serveThenTruncate(size))
	defer srv.Close()

	m := newDownloadManager(t, srv.URL)
	transferCtx := startTransfer(t, m, size)

	state := newDownloadState(1, 10, "movie.mkv")
	if err := m.downloadFile(state); err == nil {
		t.Fatal("expected the truncated download to fail")
	}
	requireProgressWasReported(t, state)
	peak := transferCtx.GetReportedDownloaded()
	if peak == 0 {
		t.Fatal("the failed attempt reported no bytes; the test would prove nothing")
	}

	m.rollbackAttemptBytes(state)

	if downloaded, _, _, _ := transferCtx.GetProgress(); downloaded != 0 {
		t.Errorf("exact count after rollback = %d, want 0", downloaded)
	}
	if got := transferCtx.GetReportedDownloaded(); got != peak {
		t.Errorf("reported count fell from %d to %d during the retry", peak, got)
	}
	if speed, eta := transferCtx.GetLocalProgress(); speed != 0 || !eta.IsZero() {
		t.Errorf("speed %.0f and ETA %v survive a failed attempt", speed, eta)
	}
}

// TestSpeedFallsToZeroWhileNothingArrives: the monitor publishes speed on
// every tick, so a download that stops receiving reports zero, not its last
// good speed. A short window makes "zero" reachable inside a test.
func TestSpeedFallsToZeroWhileNothingArrives(t *testing.T) {
	const size = 1 << 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.WriteHeader(http.StatusOK)
		writeSlowly(w, size/2)
		time.Sleep(60 * tickInterval) // go quiet, then hang up short
	}))
	defer srv.Close()

	m := newDownloadManager(t, srv.URL)
	transferCtx := startTransfer(t, m, size)

	state := newDownloadState(1, 10, "movie.mkv")
	state.rate = &rateWindow{duration: 10 * tickInterval}
	if err := m.downloadFile(state); err == nil {
		t.Fatal("expected the truncated download to fail")
	}
	requireProgressWasReported(t, state)
	if speed, _ := transferCtx.GetLocalProgress(); speed != 0 {
		t.Errorf("speed = %.0f B/s after a long silence; the last good speed was kept", speed)
	}
}

// TestFinishedFileClearsSpeed: once a file is done its speed and ETA describe
// nothing, and must not go on being reported.
func TestFinishedFileClearsSpeed(t *testing.T) {
	const size = 1 << 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.WriteHeader(http.StatusOK)
		writeSlowly(w, size)
	}))
	defer srv.Close()

	m := newDownloadManager(t, srv.URL)
	transferCtx := startTransfer(t, m, size)

	if err := m.downloadFile(newDownloadState(1, 10, "movie.mkv")); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if speed, eta := transferCtx.GetLocalProgress(); speed != 0 || !eta.IsZero() {
		t.Errorf("speed %.0f and ETA %v survive a finished file", speed, eta)
	}
}

// TestStalledMeansAWorkerHearsNothing: a transfer is stalled only when a
// worker holds one of its files and nothing has arrived for StallAfter. One
// that waits in the queue for a free worker is waiting, however long, and one
// whose bytes are all in is never stalled.
func TestStalledMeansAWorkerHearsNothing(t *testing.T) {
	long := time.Now().Add(-2 * StallAfter)

	queued := NewTransferContext(1, 1, TransferLifecycleDownloading)
	queued.SetTotalSize(100)
	queued.MarkProgress(long)
	if queued.IsStalled() {
		t.Error("a transfer waiting for a worker is stalled")
	}

	silent := NewTransferContext(1, 1, TransferLifecycleDownloading)
	silent.SetTotalSize(100)
	silent.BeginFile(long)
	if !silent.IsStalled() {
		t.Error("a worker heard nothing for twice StallAfter, yet not stalled")
	}
	silent.MarkProgress(time.Now())
	if silent.IsStalled() {
		t.Error("bytes just arrived, yet stalled")
	}

	fresh := NewTransferContext(1, 1, TransferLifecycleDownloading)
	fresh.SetTotalSize(100)
	fresh.MarkProgress(long)
	fresh.BeginFile(time.Now())
	if fresh.IsStalled() {
		t.Error("a worker that just started is stalled because of an old gap")
	}

	ended := NewTransferContext(1, 1, TransferLifecycleDownloading)
	ended.SetTotalSize(100)
	ended.BeginFile(long)
	ended.EndFile()
	if ended.IsStalled() {
		t.Error("no worker holds a file any more, yet stalled")
	}

	// A download that keeps hanging: each attempt ends and a new one starts,
	// with a retry delay between rounds. Silence counts from the first
	// attempt, and the delay is part of the stall.
	hang := NewTransferContext(1, 1, TransferLifecycleDownloading)
	hang.SetTotalSize(100)
	hang.BeginFile(long)
	hang.RetryScheduled()
	hang.EndFile()
	if !hang.IsStalled() {
		t.Error("a hanging file waiting out a retry delay is not stalled")
	}
	hang.RetryDone()
	hang.BeginFile(time.Now())
	if !hang.IsStalled() {
		t.Error("a new attempt on a file silent since long ago restarted the stall clock")
	}
	hang.MarkProgress(time.Now())
	if hang.IsStalled() {
		t.Error("bytes arrived, yet stalled")
	}

	done := NewTransferContext(1, 1, TransferLifecycleDownloading)
	done.SetTotalSize(100)
	done.AddDownloadedBytes(100)
	done.BeginFile(long)
	if done.IsStalled() {
		t.Error("every byte is in, yet stalled")
	}
}

// TestDownloadHoldsAWorker: while downloadFile runs it counts as a worker on
// the transfer, and not after, whatever the outcome.
func TestDownloadHoldsAWorker(t *testing.T) {
	const size = 1 << 20
	srv := httptest.NewServer(serveThenTruncate(size))
	defer srv.Close()

	m := newDownloadManager(t, srv.URL)
	transferCtx := startTransfer(t, m, size)

	during := make(chan bool, 1)
	go func() {
		time.Sleep(5 * tickInterval)
		transferCtx.mu.RLock()
		during <- transferCtx.workers == 1
		transferCtx.mu.RUnlock()
	}()
	_ = m.downloadFile(newDownloadState(1, 10, "movie.mkv"))
	if !<-during {
		t.Error("no worker was counted while the file downloaded")
	}
	transferCtx.mu.RLock()
	defer transferCtx.mu.RUnlock()
	if transferCtx.workers != 0 {
		t.Errorf("workers = %d after the download returned, want 0", transferCtx.workers)
	}
}

// TestScheduledRetryCountsAsActive: while a failed file waits out its retry
// delay, the transfer counts as active for stall reporting, and stops
// counting once the wait ends.
func TestScheduledRetryCountsAsActive(t *testing.T) {
	m := newDownloadManager(t, "http://127.0.0.1:1")
	transferCtx := startTransfer(t, m, 100)
	m.downloadRetryDelay = func(int) (time.Duration, bool) { return 20 * tickInterval, true }

	if !m.scheduleDownloadRetry(downloadJob{FileID: 10, Name: "movie.mkv", TransferID: 1}, errors.New("connection reset")) {
		t.Fatal("retry was not scheduled")
	}
	transferCtx.mu.RLock()
	pending := transferCtx.retriesPending
	transferCtx.mu.RUnlock()
	if pending != 1 {
		t.Fatalf("retriesPending = %d while waiting, want 1", pending)
	}
	m.cancel()
	close(m.stopChan)
	m.workerWg.Wait()
	transferCtx.mu.RLock()
	defer transferCtx.mu.RUnlock()
	if transferCtx.retriesPending != 0 {
		t.Errorf("retriesPending = %d after the wait ended, want 0", transferCtx.retriesPending)
	}
}

// A retry whose delay has ended but cannot enter a full queue is only
// waiting for a worker; it must not read stalled.
func TestRetryWaitingForRoomIsNotStalled(t *testing.T) {
	m := newDownloadManager(t, "http://127.0.0.1:1")
	transferCtx := startTransfer(t, m, 100)
	// Another transfer's files fill the queue.
	m.coordinator.InitiateTransfer(2, "pack", 200, 99)
	_ = m.coordinator.StartDownload(2)
	for i := 0; i < cap(m.jobs); i++ {
		m.jobs <- downloadJob{FileID: int64(1000 + i), TransferID: 2}
	}
	// The file of transfer 1 failed fast three times; its attempt began long ago.
	transferCtx.BeginFile(time.Now().Add(-2 * StallAfter))
	transferCtx.EndFile()

	m.downloadRetryDelay = func(int) (time.Duration, bool) { return time.Millisecond, true }
	if !m.scheduleDownloadRetry(downloadJob{FileID: 10, Name: "movie.mkv", TransferID: 1}, errors.New("connection reset")) {
		t.Fatal("not scheduled")
	}
	time.Sleep(200 * time.Millisecond) // retry delay long over; job waits for room in the queue
	transferCtx.mu.RLock()
	pending, workers := transferCtx.retriesPending, transferCtx.workers
	transferCtx.mu.RUnlock()
	if pending != 0 || workers != 0 {
		t.Errorf("retriesPending=%d workers=%d once the delay is over, want 0 and 0", pending, workers)
	}
	if transferCtx.IsStalled() {
		t.Error("a file only waiting for a free worker reads stalled")
	}
	close(m.stopChan)
	m.workerWg.Wait()
}
