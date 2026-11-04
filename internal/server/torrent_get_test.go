package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/elsbrock/go-putio"
	"github.com/elsbrock/plundrio/internal/config"
	"github.com/elsbrock/plundrio/internal/download"
)

// getTorrent runs handleTorrentGet and returns the single torrent map in the response.
func getTorrent(t *testing.T, s *Server) map[string]interface{} {
	t.Helper()
	res, err := s.handleTorrentGet(context.Background(), json.RawMessage(`{"fields":["isFinished","status"]}`))
	if err != nil {
		t.Fatalf("handleTorrentGet error: %v", err)
	}
	torrents := res.(map[string]interface{})["torrents"].([]map[string]interface{})
	if len(torrents) != 1 {
		t.Fatalf("expected 1 torrent, got %d", len(torrents))
	}
	return torrents[0]
}

func serverWithContext(t *testing.T, ctx *download.TransferContext) *Server {
	t.Helper()
	cfg := &config.Config{TargetDir: "/downloads", FolderID: 100, UseCategoriesTarget: true}
	dl := &torrentAddDownloadService{
		transfers: []*putio.Transfer{
			{ID: 7, Hash: "abc", Name: "test-show", Status: "COMPLETED", PercentDone: 100, Size: 1000},
		},
		contexts: map[int64]*download.TransferContext{7: ctx},
	}
	dl.SetCategory(7, "tv")
	return newTestServer(cfg, &mockPutioClient{}, dl)
}

// TestHandleTorrentGet_ProcessedIsFinished: once the local copy is done and
// put.io is cleaned up, the *arr is told the torrent has met its seeding goal,
// so it imports the item and sends torrent-remove.
func TestHandleTorrentGet_ProcessedIsFinished(t *testing.T) {
	tr := getTorrent(t, serverWithContext(t, download.NewTransferContext(7, 3, download.TransferLifecycleProcessed)))

	if tr["isFinished"] != true {
		t.Errorf("isFinished = %v, want true", tr["isFinished"])
	}
	if tr["status"] != trStatusSeed {
		t.Errorf("status = %v, want %d (seeding)", tr["status"], trStatusSeed)
	}
	if tr["seedIdleMode"] != transmissionLimitModeSingle || tr["secondsSeeding"] != int64(1) {
		t.Errorf("seedIdleMode/secondsSeeding = %v/%v, want the idle limit already passed",
			tr["seedIdleMode"], tr["secondsSeeding"])
	}
}

// TestHandleTorrentGet_UnfinishedIsNotFinished: a transfer still copying must
// never tell the *arr it may be removed.
func TestHandleTorrentGet_UnfinishedIsNotFinished(t *testing.T) {
	for _, state := range []download.TransferLifecycleState{
		download.TransferLifecycleDownloading,
		download.TransferLifecycleCompleted,
		download.TransferLifecycleFailed,
		download.TransferLifecycleNeedsReview,
	} {
		tr := getTorrent(t, serverWithContext(t, download.NewTransferContext(7, 3, state)))
		if tr["isFinished"] != false {
			t.Errorf("%s: isFinished = %v, want false", state, tr["isFinished"])
		}
	}
}

// TestHandleTorrentGet_ExtraFieldsAlwaysPresent: fileCount, file-count and
// labels are fields Transmission clients ask for.
func TestHandleTorrentGet_ExtraFieldsAlwaysPresent(t *testing.T) {
	tr := getTorrent(t, serverWithContext(t, download.NewTransferContext(7, 3, download.TransferLifecycleDownloading)))

	if tr["fileCount"] != 3 || tr["file-count"] != 3 {
		t.Errorf("fileCount/file-count = %v/%v, want 3/3", tr["fileCount"], tr["file-count"])
	}
	labels, ok := tr["labels"].([]string)
	if !ok || len(labels) != 1 || labels[0] != "tv" {
		t.Errorf("labels = %v, want [tv]", tr["labels"])
	}
}
