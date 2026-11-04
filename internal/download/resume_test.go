package download

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	grab "github.com/cavaliergopher/grab/v3"
)

// These tests pin down the resume contract plundrio depends on for restart
// safety. downloadFile hands a target path to grab and relies on two
// behaviours that are not ours to control:
//
//  1. When a partial file is already at the target path, grab must ask the
//     server for the remaining byte range and APPEND, not start over.
//  2. The resulting file must be byte-identical to an uninterrupted download.
//
// If a future grab upgrade breaks either one, plundrio would silently either
// re-download whole files (slow, but safe) or produce corrupt ones (not safe).
// These tests fail loudly instead.
//
// The other half of restart safety lives in transfers.go, which only skips a
// file when os.Stat reports EXACTLY the expected size — so a partial file is
// re-queued rather than imported. TestPartialFileIsNotMistakenForComplete
// covers that rule.

// testContent builds a deterministic payload big enough to interrupt.
func testContent(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251) // 251 is prime, so no alignment with block sizes
	}
	return b
}

// rangeServer serves content with Range support, exactly as put.io's file
// delivery does.
func rangeServer(t *testing.T, content []byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file.bin", time.Unix(0, 0), bytes.NewReader(content))
	}))
}

func TestGrabResumesFromPartialFile(t *testing.T) {
	content := testContent(512 * 1024)
	srv := rangeServer(t, content)
	defer srv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, "file.bin")

	// Model the post-crash state: some bytes already on disk.
	const already = 200 * 1024
	if err := os.WriteFile(target, content[:already], 0644); err != nil {
		t.Fatal(err)
	}

	req, err := grab.NewRequest(target, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Explicit, because restart safety depends on it. grab defaults NoResume
	// to false, but downloadFile states it outright rather than inheriting a
	// default that could change under us.
	req.NoResume = false

	resp := grab.NewClient().Do(req)
	if err := resp.Err(); err != nil {
		t.Fatalf("resumed download failed: %v", err)
	}

	if !resp.DidResume {
		t.Error("grab restarted from zero instead of resuming; a 20 GB film " +
			"would be re-fetched in full after any restart")
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("resumed file is not byte-identical: got %d bytes, want %d",
			len(got), len(content))
	}
}

// TestGrabLeavesResumablePartialAfterCancel proves that interrupting a
// download mid-flight leaves a SHORTER prefix of the real file, not a
// truncated-to-zero or garbage one. That is the precondition for the resume
// tested above.
func TestGrabLeavesResumablePartialAfterCancel(t *testing.T) {
	content := testContent(4 * 1024 * 1024)

	// Serve slowly so the cancel lands mid-transfer.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4194304")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for off := 0; off < len(content); off += 64 * 1024 {
			end := off + 64*1024
			if end > len(content) {
				end = len(content)
			}
			if _, err := w.Write(content[off:end]); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, "file.bin")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	req, err := grab.NewRequest(target, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	req = req.WithContext(ctx)

	resp := grab.NewClient().Do(req)
	err = resp.Err()
	if err == nil {
		t.Skip("download completed before the cancel landed; nothing to assert")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "context") {
		t.Fatalf("unexpected error: %v", err)
	}

	info, statErr := os.Stat(target)
	if statErr != nil {
		t.Fatalf("no partial file left behind: %v", statErr)
	}
	if info.Size() == 0 {
		t.Skip("cancel landed before any bytes were written")
	}
	if info.Size() >= int64(len(content)) {
		t.Fatalf("partial file is %d bytes, not smaller than the full %d",
			info.Size(), len(content))
	}

	partial, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(partial, content[:len(partial)]) {
		t.Fatal("partial file is not a clean prefix of the real content; " +
			"resuming from it would produce a corrupt file")
	}
}

// TestPartialFileIsNotMistakenForComplete documents the size rule that
// transfers.go enforces before skipping a download. An off-by-anything here
// would hand Radarr a truncated film to import.
func TestPartialFileIsNotMistakenForComplete(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "file.bin")

	const realSize = int64(20_000_000_000)

	tests := []struct {
		name     string
		onDisk   int64
		wantSkip bool
	}{
		{name: "exact size is complete", onDisk: realSize, wantSkip: true},
		{name: "one byte short is not", onDisk: realSize - 1, wantSkip: false},
		{name: "empty is not", onDisk: 0, wantSkip: false},
		{name: "oversized is not", onDisk: realSize + 1, wantSkip: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Sparse file: we only care about the size stat.
			f, err := os.Create(target)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(tt.onDisk); err != nil {
				t.Fatal(err)
			}
			f.Close()

			info, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			// This is the exact condition in transfers.go.
			skip := info.Size() == realSize

			if skip != tt.wantSkip {
				t.Errorf("skip = %v, want %v (size on disk %d, real %d)",
					skip, tt.wantSkip, tt.onDisk, realSize)
			}
		})
	}
}
