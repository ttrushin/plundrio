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

func processedServer(t *testing.T, stopWhenComplete bool) *Server {
	t.Helper()
	cfg := &config.Config{TargetDir: "/downloads", FolderID: 100, StopTransferWhenComplete: stopWhenComplete}
	dl := newMockDownloadService()
	dl.transfers = []*putio.Transfer{
		{ID: 7, Hash: "abc", Name: "test-show", Status: "SEEDING", Size: 1000, SecondsSeeding: 42},
	}
	dl.contexts[7] = download.NewTransferContext(7, 3, download.TransferLifecycleProcessed)
	dl.SetCategory(7, "tv")
	return newTestServer(cfg, &mockPutioClient{}, dl)
}

func TestHandleTorrentGet_StopWhenComplete(t *testing.T) {
	tr := getTorrent(t, processedServer(t, true))

	if tr["isFinished"] != true {
		t.Errorf("isFinished = %v, want true", tr["isFinished"])
	}
	if tr["status"] != trStatusStopped {
		t.Errorf("status = %v, want %d (stopped)", tr["status"], trStatusStopped)
	}
	if tr["seedRatioMode"] != 1 {
		t.Errorf("seedRatioMode = %v, want 1", tr["seedRatioMode"])
	}
	if tr["seedRatioLimit"] != 0.0 {
		t.Errorf("seedRatioLimit = %v, want 0", tr["seedRatioLimit"])
	}
}

func TestHandleTorrentGet_DefaultKeepsSeeding(t *testing.T) {
	tr := getTorrent(t, processedServer(t, false))

	if tr["isFinished"] != false {
		t.Errorf("isFinished = %v, want false (default)", tr["isFinished"])
	}
	if tr["status"] != trStatusSeed {
		t.Errorf("status = %v, want %d (seeding)", tr["status"], trStatusSeed)
	}
	if tr["seedRatioMode"] != 0 {
		t.Errorf("seedRatioMode = %v, want 0 (global) when not finished", tr["seedRatioMode"])
	}
}

func TestHandleTorrentGet_ExtraFieldsAlwaysPresent(t *testing.T) {
	// The fileCount/labels/secondsSeeding fields are populated regardless of the
	// stop-transfer-when-complete flag.
	tr := getTorrent(t, processedServer(t, false))

	if tr["fileCount"] != 3 || tr["file-count"] != 3 {
		t.Errorf("fileCount/file-count = %v/%v, want 3/3", tr["fileCount"], tr["file-count"])
	}
	if tr["secondsSeeding"] != 42 {
		t.Errorf("secondsSeeding = %v, want 42", tr["secondsSeeding"])
	}
	labels, ok := tr["labels"].([]string)
	if !ok || len(labels) != 1 || labels[0] != "tv" {
		t.Errorf("labels = %v, want [tv]", tr["labels"])
	}
}
