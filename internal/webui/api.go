package webui

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/elsbrock/go-putio"
	"github.com/elsbrock/plundrio/internal/download"
	"github.com/elsbrock/plundrio/internal/server"
)

// Phase names. These are plundrio's own vocabulary, NOT Transmission's — the
// whole point of this API is to say things Transmission cannot express.
const (
	PhaseQueued      = "queued"      // put.io is not fetching right now: not started, waiting, or assembling the files
	PhaseFetching    = "fetching"    // put.io pulling from the swarm
	PhaseHandover    = "handover"    // put.io done, local download not started
	PhaseDownloading = "downloading" // plundrio pulling from put.io to disk
	PhaseCompleting  = "completing"  // files on disk, cleaning up put.io
	PhaseDone        = "done"        // finished and cleaned up
	PhaseFailed      = "failed"      // transfer failed
	PhaseCancelled   = "cancelled"   // transfer cancelled
	PhaseReview      = "review"      // put.io source gone with no proof of a local copy; a person must look
	PhaseRemoving    = "removing"    // the *arr asked to remove it; put.io is being cleaned up
)

// PutioSide is what put.io reports about the swarm fetch — the first phase,
// which the Transmission view collapses into the same number as the second.
//
// SpeedBps and PeersSendingToUs are the interesting ones: they answer "is the
// swarm actually feeding us?", which is exactly the question a flat *arr
// progress bar cannot.
type PutioSide struct {
	Status           string `json:"status"`
	StatusMessage    string `json:"status_message,omitempty"`
	PercentDone      int    `json:"percent_done"`
	Size             int64  `json:"size"`
	Downloaded       int64  `json:"downloaded"`
	Uploaded         int64  `json:"uploaded"`
	SpeedBps         int    `json:"speed_bps"`
	PeersConnected   int    `json:"peers_connected"`
	PeersSendingToUs int    `json:"peers_sending_to_us"`
	ErrorMsg         string `json:"error_message,omitempty"`
}

// LocalSide is what plundrio knows about the download to disk. None of this
// reaches an *arr; it is the half the Transmission protocol cannot express.
type LocalSide struct {
	State          string  `json:"state"`
	TotalBytes     int64   `json:"total_bytes"`
	DownloadedByte int64   `json:"downloaded_bytes"`
	PercentDone    float64 `json:"percent_done"`
	SpeedBps       float64 `json:"speed_bps"`
	ETA            *string `json:"eta"`
	ETASeconds     *int64  `json:"eta_seconds"`
	FilesTotal     int32   `json:"files_total"`
	FilesCompleted int32   `json:"files_completed"`
	FilesFailed    int32   `json:"files_failed"`
	Error          string  `json:"error,omitempty"`
	// Stalled is true when the transfer is downloading but no bytes have
	// arrived for longer than download.StallAfter. This is the signal a
	// watchdog wants and cannot get from the Transmission view, where a
	// fetch-phase pause and a dead download look identical.
	Stalled bool `json:"stalled"`

	// LastProgressAt is when bytes last actually arrived, or null if none
	// ever have. Answers "how long has it been like this?" directly.
	LastProgressAt *string `json:"last_progress_at"`
}

// ReportedSide is exactly what Radarr or Sonarr is being told, so a divergence
// between what plundrio knows and what the *arr sees is visible at a glance.
type ReportedSide struct {
	server.ReportedProgress
	StatusName string `json:"status_name"`
}

// TransferView is one transfer, both phases, plus the reported view.
type TransferView struct {
	ID             int64        `json:"id"`
	Name           string       `json:"name"`
	Hash           string       `json:"hash"`
	Category       string       `json:"category"`
	Phase          string       `json:"phase"`
	OverallPercent float64      `json:"overall_percent"`
	Putio          PutioSide    `json:"putio"`
	Local          *LocalSide   `json:"local"`
	Reported       ReportedSide `json:"reported_to_arr"`
}

func (s *Server) handleTransfers(w http.ResponseWriter, r *http.Request) {
	views := s.transferViews()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"count":     len(views),
		"transfers": views,
	})
}

func (s *Server) handleTransfer(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "transfer id must be a number")
		return
	}
	for _, v := range s.transferViews() {
		if v.ID == id {
			writeJSON(w, http.StatusOK, v)
			return
		}
	}
	writeError(w, http.StatusNotFound, fmt.Sprintf("no transfer with id %d", id))
}

func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	info, err := s.client.GetAccountInfo(r.Context())
	if err != nil {
		// 502: the failure is upstream at put.io, not in this service.
		writeError(w, http.StatusBadGateway, "put.io account lookup failed: "+err.Error())
		return
	}

	var usedPct float64
	if info.Disk.Size > 0 {
		usedPct = float64(info.Disk.Used) / float64(info.Disk.Size) * 100
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"username":          info.Username,
		"disk_size":         info.Disk.Size,
		"disk_used":         info.Disk.Used,
		"disk_available":    info.Disk.Avail,
		"disk_used_percent": usedPct,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	views := s.transferViews()

	counts := map[string]int{}
	stalled := 0
	for _, v := range views {
		counts[v.Phase]++
		if v.Local != nil && v.Local.Stalled {
			stalled++
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":             "ok",
		"uptime_seconds":     int64(time.Since(s.startedAt).Seconds()),
		"target_dir":         s.cfg.TargetDir,
		"putio_folder":       s.cfg.PutioFolder,
		"worker_count":       s.cfg.WorkerCount,
		"transfers_total":    len(views),
		"transfers_by_phase": counts,
		"stalled":            stalled,
	})
}

// handleMetrics renders Prometheus text format. Deliberately hand-rolled: one
// small exposition endpoint is not worth a dependency, and this keeps the
// binary free of a metrics library.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	views := s.transferViews()

	var b strings.Builder
	writeMetric := func(name, help, typ string, write func(*strings.Builder)) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
		write(&b)
	}

	writeMetric("plundrio_transfers", "Transfers by phase.", "gauge", func(b *strings.Builder) {
		counts := map[string]int{}
		for _, p := range []string{PhaseQueued, PhaseFetching, PhaseHandover,
			PhaseDownloading, PhaseCompleting, PhaseDone, PhaseFailed, PhaseCancelled, PhaseReview, PhaseRemoving} {
			counts[p] = 0
		}
		for _, v := range views {
			counts[v.Phase]++
		}
		phases := make([]string, 0, len(counts))
		for p := range counts {
			phases = append(phases, p)
		}
		sort.Strings(phases)
		for _, p := range phases {
			fmt.Fprintf(b, "plundrio_transfers{phase=%q} %d\n", p, counts[p])
		}
	})

	writeMetric("plundrio_local_speed_bytes_per_second",
		"Current local download speed, per transfer.", "gauge", func(b *strings.Builder) {
			for _, v := range views {
				if v.Local != nil {
					fmt.Fprintf(b, "plundrio_local_speed_bytes_per_second{id=\"%d\",name=%q} %.0f\n",
						v.ID, v.Name, v.Local.SpeedBps)
				}
			}
		})

	writeMetric("plundrio_transfer_percent",
		"Overall progress across both phases, 0-100.", "gauge", func(b *strings.Builder) {
			for _, v := range views {
				fmt.Fprintf(b, "plundrio_transfer_percent{id=\"%d\",name=%q} %.2f\n",
					v.ID, v.Name, v.OverallPercent)
			}
		})

	writeMetric("plundrio_stalled_transfers",
		"Transfers downloading with no bytes in the speed window.", "gauge", func(b *strings.Builder) {
			n := 0
			for _, v := range views {
				if v.Local != nil && v.Local.Stalled {
					n++
				}
			}
			fmt.Fprintf(b, "plundrio_stalled_transfers %d\n", n)
		})

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}

// transferViews builds the full picture for every transfer put.io knows about.
func (s *Server) transferViews() []TransferView {
	transfers := s.transfers.GetTransfers()
	views := make([]TransferView, 0, len(transfers))

	for _, t := range transfers {
		if t == nil {
			continue
		}
		ctx, hasCtx := s.transfers.GetTransferContext(t.ID)
		views = append(views, s.buildView(t, ctx, hasCtx))
	}

	// Stable order so the UI does not jump around between polls.
	sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })
	return views
}

func (s *Server) buildView(t *putio.Transfer, ctx *download.TransferContext, hasCtx bool) TransferView {
	view := TransferView{
		ID:       t.ID,
		Name:     t.Name,
		Hash:     t.Hash,
		Category: s.transfers.GetCategory(t.ID),
		Putio: PutioSide{
			Status:           t.Status,
			StatusMessage:    t.StatusMessage,
			PercentDone:      t.PercentDone,
			Size:             int64(t.Size),
			Downloaded:       t.Downloaded,
			Uploaded:         t.Uploaded,
			SpeedBps:         t.DownloadSpeed,
			PeersConnected:   t.PeersConnected,
			PeersSendingToUs: t.PeersSendingToUs,
			ErrorMsg:         t.ErrorMessage,
		},
	}

	reported := s.reporter.Reported(t)
	view.Reported = ReportedSide{
		ReportedProgress: reported,
		StatusName:       server.TransmissionStatusName(reported.Status),
	}
	view.OverallPercent = reported.PercentDone * 100

	if hasCtx && ctx != nil {
		view.Local = buildLocalSide(ctx)
	}
	view.Phase = agreeWithReported(derivePhase(t, ctx, hasCtx, s.transfers.NeedsReview(t.ID), s.transfers.RemovalPending(t.ID)), reported)

	return view
}

func buildLocalSide(ctx *download.TransferContext) *LocalSide {
	downloaded, total, completed, failed := ctx.GetProgress()
	speed, eta := ctx.GetLocalProgress()
	state := ctx.GetState()

	local := &LocalSide{
		State:          state.String(),
		TotalBytes:     total,
		DownloadedByte: downloaded,
		SpeedBps:       speed,
		FilesTotal:     ctx.TotalFiles,
		FilesCompleted: completed,
		FilesFailed:    failed,
	}
	if total > 0 {
		local.PercentDone = float64(downloaded) / float64(total) * 100
	}
	if err := ctx.GetError(); err != nil {
		local.Error = err.Error()
	}
	if !eta.IsZero() {
		formatted := eta.UTC().Format(time.RFC3339)
		local.ETA = &formatted
		secs := int64(time.Until(eta).Seconds())
		if secs < 0 {
			secs = 0
		}
		local.ETASeconds = &secs
	}

	// Elapsed time since bytes last arrived, NOT a zero speed: the rate
	// window reports zero for the opening moments of every download, before
	// it has the history to measure. See TransferContext.IsStalled.
	local.Stalled = ctx.IsStalled()
	if last := ctx.GetLastProgress(); !last.IsZero() {
		formatted := last.UTC().Format(time.RFC3339)
		local.LastProgressAt = &formatted
	}

	return local
}

// derivePhase names where a transfer actually is. The distinction that matters
// most is handover — put.io has finished and the local download has not
// started. That gap used to be reported to Radarr as 100% complete.
//
// A review hold comes first: it can exist before the monitor has restored a
// context after a restart, and it means a person has to decide.
func derivePhase(t *putio.Transfer, ctx *download.TransferContext, hasCtx bool, needsReview, removalPending bool) string {
	if needsReview {
		return PhaseReview
	}
	// Every torrent-remove passes through here for a few seconds, so it must
	// not read as failed. One whose remote deletion keeps failing stays here,
	// and the *arr shows its error.
	if removalPending {
		return PhaseRemoving
	}
	if hasCtx && ctx != nil {
		switch ctx.GetState() {
		case download.TransferLifecycleNeedsReview:
			return PhaseReview
		case download.TransferLifecycleProcessed:
			return PhaseDone
		case download.TransferLifecycleCompleted:
			return PhaseCompleting
		case download.TransferLifecycleFailed:
			return PhaseFailed
		case download.TransferLifecycleCancelled:
			return PhaseCancelled
		case download.TransferLifecycleDownloading:
			// Waiting for a worker, not downloading. The pool is finite, so
			// a transfer can sit here having never started OR having been
			// set aside part-way through. Both look identical to a user and
			// to Decluttarr: no bytes are arriving.
			//
			// This deliberately uses the SAME test as the Transmission
			// status in server/progress.go, so plundrio's UI and what the
			// *arr is told can never disagree -- that divergence is what
			// made The Gorge read "downloading, stalled" while Radarr was
			// told "downloading" and put.io held every byte.
			lastAt := ctx.GetLastProgress()
			if lastAt.IsZero() || time.Since(lastAt) > download.StallAfter {
				return PhaseHandover
			}
			return PhaseDownloading
		}
	}

	// The same split fetchPhaseStatus makes for the *arr: only an active
	// swarm fetch is fetching.
	switch t.Status {
	case "DOWNLOADING":
		return PhaseFetching
	case "ERROR":
		return PhaseFailed
	case "COMPLETED", "SEEDING":
		return PhaseHandover
	default:
		return PhaseQueued
	}
}

// agreeWithReported brings the phase into line with what the *arr is told
// where plundrio's own state cannot see it: progress held above what a
// retried transfer has (told download-waiting), and a transfer stopped with
// an error by a bad file list.
func agreeWithReported(phase string, reported server.ReportedProgress) string {
	switch {
	case reported.Status == 0 && reported.Error != "" &&
		phase != PhaseFailed && phase != PhaseReview && phase != PhaseCancelled && phase != PhaseRemoving:
		return PhaseFailed
	case reported.Status == 3 && phase == PhaseDownloading:
		return PhaseHandover
	case reported.Status == 3 && phase == PhaseFetching:
		return PhaseQueued
	}
	return phase
}
