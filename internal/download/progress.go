package download

import (
	"context"
	"time"

	grab "github.com/cavaliergopher/grab/v3"
	"github.com/elsbrock/plundrio/internal/log"
)

// trackDownloadProgress reports grab's progress until done is closed, the
// context is cancelled, or the download stalls past DownloadStallTimeout.
//
// It runs on the caller's goroutine — callers start it with `go` and wait for
// it to return before touching the byte accounting, so no progress update can
// land after the download has been settled.
//
// cancelDownload aborts the request when a stall is detected.
//
// It publishes to the transfer context, which is what the Transmission RPC
// layer reports to the *arr clients and what the status API shows. Two rules
// govern it:
//
//  1. Publish speed and ETA on EVERY tick, including ticks where nothing
//     arrived. A loop that only publishes when bytes arrive leaves a stalled
//     download advertising its last healthy speed indefinitely, and anything
//     reading rateDownload is then blind to exactly the condition it exists
//     to detect.
//
//  2. Speed is a sliding window, not an average since the start. See rate.go.
func (m *Manager) trackDownloadProgress(
	ctx context.Context,
	state *DownloadState,
	resp *grab.Response,
	done <-chan struct{},
	progressTicker *time.Ticker,
	cancelDownload context.CancelCauseFunc,
) {
	log.Info("download").
		Str("file_name", state.Name).
		Float64("size_mb", float64(resp.Size())/1024/1024).
		Msg("Starting download")

	// Get transfer context to update downloaded bytes
	transferCtx, exists := m.coordinator.GetTransferContext(state.TransferID)
	if !exists {
		log.Error("download").
			Str("file_name", state.Name).
			Int64("transfer_id", state.TransferID).
			Msg("Transfer context not found during download")
	}

	// Tracks when the byte count last advanced, for stall detection.
	lastAdvance := time.Now()

	// The rate window and lastSeen are seeded on the first tick that knows the
	// file size. grab reads any partial file on disk before it learns the size,
	// so by then BytesComplete includes the resumed prefix. Seeding there means
	// the prefix is never measured as throughput and never counts as bytes
	// that arrived over the wire.
	seeded := false
	var lastSeen int64

	for {
		select {
		case <-progressTicker.C:
			totalSize := resp.Size()
			if totalSize <= 0 {
				continue
			}

			now := time.Now()
			bytesComplete := resp.BytesComplete()
			if !seeded {
				if state.rate == nil {
					state.rate = newRateWindow()
				}
				state.rate.Reset(now, bytesComplete)
				lastSeen = bytesComplete
				seeded = true
			}
			speed := state.rate.Observe(now, bytesComplete)
			eta := etaFrom(now, totalSize-bytesComplete, speed)

			state.mu.Lock()
			bytesDelta := bytesComplete - state.downloaded
			state.downloaded = bytesComplete
			state.Progress = resp.Progress()
			state.ETA = eta
			state.LastProgress = now
			state.mu.Unlock()

			arrived := bytesComplete > lastSeen
			if arrived {
				lastSeen = bytesComplete
			}

			if exists {
				if bytesDelta > 0 {
					transferCtx.AddDownloadedBytes(bytesDelta)
				}
				if arrived {
					transferCtx.MarkProgress(now)
				}
				// Published unconditionally: a stall must be visible.
				transferCtx.SetLocalProgress(speed, eta)

				downloadedSize, transferTotal, _, _ := transferCtx.GetProgress()
				log.Debug("download").
					Str("file_name", state.Name).
					Int64("transfer_id", state.TransferID).
					Int64("bytes_delta", bytesDelta).
					Int64("transfer_downloaded", downloadedSize).
					Int64("transfer_total", transferTotal).
					Msg("Updated transfer downloaded bytes")
			}

			logEvent := log.Info("download").
				Str("file_name", state.Name).
				Float64("progress_percent", float64(bytesComplete)/float64(totalSize)*100).
				Float64("downloaded_mb", float64(bytesComplete)/1024/1024).
				Float64("total_mb", float64(totalSize)/1024/1024).
				Float64("speed_mbps", speed/1024/1024)
			if eta.IsZero() {
				logEvent = logEvent.Str("eta", "unknown")
			} else {
				logEvent = logEvent.Str("eta", time.Until(eta).Round(time.Second).String())
			}
			logEvent.Msg("Download progress")

			// Stall detection: grab has no timeout of its own, so without this
			// a wedged connection would pin this worker until process exit.
			if bytesDelta > 0 {
				lastAdvance = now
				continue
			}
			if stalled := time.Since(lastAdvance); stalled >= m.dlConfig.DownloadStallTimeout {
				log.Warn("download").
					Str("file_name", state.Name).
					Dur("stalled_for", stalled).
					Msg("Download stalled, cancelling")
				cancelDownload(errDownloadStalled)
				return
			}
		case <-ctx.Done():
			log.Info("download").
				Str("file_name", state.Name).
				Msg("Download cancelled")
			return
		case <-done:
			return
		}
	}
}
