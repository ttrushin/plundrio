package server

import (
	"github.com/elsbrock/go-putio"
)

// ReportedProgress is exactly what the Transmission RPC layer tells an *arr
// about one transfer.
type ReportedProgress struct {
	PercentDone   float64 `json:"percent_done"`
	Status        int     `json:"status"`
	LeftUntilDone int64   `json:"left_until_done"`
	// Finished is the isFinished field: the *arr may remove the torrent, so
	// it imports the item and sends torrent-remove.
	Finished bool   `json:"finished"`
	Error    string `json:"error,omitempty"`
}

// Reported computes what torrent-get would report for a transfer right now.
//
// This exists so the status API can show, side by side, what plundrio knows
// about a transfer and what Radarr or Sonarr is being told about it. A
// progress bug was once invisible in plundrio's own logs precisely because
// nothing surfaced the reported view; put the two next to each other and a
// divergence is obvious at a glance.
//
// It reads the very map torrent-get sends, so there is no second
// implementation to drift.
func (s *Server) Reported(t *putio.Transfer) ReportedProgress {
	info := s.torrentInfo(t, false)

	var r ReportedProgress
	if v, ok := info["percentDone"].(float64); ok {
		r.PercentDone = v
	}
	if v, ok := info["status"].(int); ok {
		r.Status = v
	}
	switch v := info["leftUntilDone"].(type) {
	case int64:
		r.LeftUntilDone = v
	case int:
		r.LeftUntilDone = int64(v)
	}
	if v, ok := info["isFinished"].(bool); ok {
		r.Finished = v
	}
	if v, ok := info["errorString"].(string); ok {
		r.Error = v
	}
	return r
}

// TransmissionStatusName renders a Transmission status code as the string the
// protocol's clients use, for display in the web UI.
func TransmissionStatusName(status int) string {
	switch status {
	case trStatusStopped:
		return "stopped"
	case trStatusDownloadWaiting:
		return "queued"
	case trStatusDownload:
		return "downloading"
	case trStatusSeed:
		return "seeding"
	default:
		return "unknown"
	}
}
