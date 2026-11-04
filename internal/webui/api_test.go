package webui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/elsbrock/go-putio"
	"github.com/elsbrock/plundrio/internal/config"
	"github.com/elsbrock/plundrio/internal/download"
	"github.com/elsbrock/plundrio/internal/server"
)

// fakeSource stands in for the download manager. It serves both the status
// API and a real RPC server, so the reported view in these tests is what
// torrent-get would really send.
type fakeSource struct {
	transfers  []*putio.Transfer
	contexts   map[int64]*download.TransferContext
	categories map[int64]string
	review     map[int64]bool
	removal    map[int64]bool
}

func (f *fakeSource) GetTransfers() []*putio.Transfer { return f.transfers }
func (f *fakeSource) GetTransferContext(id int64) (*download.TransferContext, bool) {
	ctx, ok := f.contexts[id]
	return ctx, ok
}
func (f *fakeSource) GetCategory(id int64) string { return f.categories[id] }
func (f *fakeSource) NeedsReview(id int64) bool   { return f.review[id] }
func (f *fakeSource) GetTransferFiles(int64) ([]download.TransferFile, error) {
	return nil, nil
}
func (f *fakeSource) SetCategory(int64, string)                  {}
func (f *fakeSource) RemoveCategory(int64)                       {}
func (f *fakeSource) RemoveTransfer(int64)                       {}
func (f *fakeSource) PrepareRemoval(int64, bool) (string, error) { return "", nil }
func (f *fakeSource) RemovalPending(id int64) bool               { return f.removal[id] }
func (f *fakeSource) PrepareReviewRetirement(context.Context, *putio.Transfer) (string, error) {
	return "", nil
}

type fakeAccount struct {
	info *putio.AccountInfo
	err  error
}

func (f *fakeAccount) GetAccountInfo(context.Context) (*putio.AccountInfo, error) {
	return f.info, f.err
}

func newTestServer(src *fakeSource, acct *fakeAccount) *Server {
	if src.contexts == nil {
		src.contexts = map[int64]*download.TransferContext{}
	}
	if src.categories == nil {
		src.categories = map[int64]string{}
	}
	cfg := &config.Config{
		TargetDir:    "/downloads",
		PutioFolder:  "inbox",
		WorkerCount:  3,
		UIListenAddr: ":9092",
	}
	return New(cfg, acct, src, server.New(cfg, nil, src))
}

func get(t *testing.T, s *Server, path string) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))

	var body map[string]interface{}
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: response is not valid JSON: %v\n%s", path, err, rec.Body.String())
		}
	}
	return rec, body
}

// localCtx builds a context whose downloaded bytes arrived just now.
func localCtx(state download.TransferLifecycleState, total, downloaded int64) *download.TransferContext {
	ctx := download.NewTransferContext(1, 1, state)
	ctx.SetTotalSize(total)
	ctx.AddDownloadedBytes(downloaded)
	if downloaded > 0 {
		ctx.MarkProgress(time.Now())
	}
	return ctx
}

// TestStalledCountsOnlyAWorkerHearingNothing: the outside watcher alerts on
// health's stalled count, so it must count a worker that hears nothing and
// never a transfer that only waits for a free worker.
func TestStalledCountsOnlyAWorkerHearingNothing(t *testing.T) {
	long := time.Now().Add(-2 * download.StallAfter)

	waiting := download.NewTransferContext(1, 2, download.TransferLifecycleDownloading)
	waiting.SetTotalSize(2000)
	waiting.AddDownloadedBytes(1000)
	waiting.MarkProgress(long)

	silent := download.NewTransferContext(2, 1, download.TransferLifecycleDownloading)
	silent.SetTotalSize(2000)
	silent.BeginFile(long)

	src := &fakeSource{
		transfers: []*putio.Transfer{
			{ID: 1, Name: "Waiting", Status: "COMPLETED", PercentDone: 100, Size: 2000},
			{ID: 2, Name: "Silent", Status: "COMPLETED", PercentDone: 100, Size: 2000},
		},
		contexts: map[int64]*download.TransferContext{1: waiting, 2: silent},
	}
	s := newTestServer(src, &fakeAccount{})

	_, health := get(t, s, "/api/v1/health")
	if health["stalled"].(float64) != 1 {
		t.Errorf("health stalled = %v, want 1 (the silent worker only)", health["stalled"])
	}
	_, body := get(t, s, "/api/v1/transfers/1")
	if body["local"].(map[string]interface{})["stalled"].(bool) {
		t.Error("a transfer waiting for a worker is reported stalled")
	}
}

// TestFilesAlreadyOnDiskAreHandover: files counted from disk after a restart
// did not arrive now, so until a byte does the phase is handover, matching
// the download-waiting status the *arr is told.
func TestFilesAlreadyOnDiskAreHandover(t *testing.T) {
	ctx := download.NewTransferContext(1, 3, download.TransferLifecycleDownloading)
	ctx.SetTotalSize(3000)
	ctx.AddDownloadedBytes(2000)
	src := &fakeSource{
		transfers: []*putio.Transfer{{ID: 1, Name: "Pack", Status: "COMPLETED", PercentDone: 100, Size: 3000}},
		contexts:  map[int64]*download.TransferContext{1: ctx},
	}
	s := newTestServer(src, &fakeAccount{})

	_, body := get(t, s, "/api/v1/transfers/1")
	if body["phase"] != PhaseHandover {
		t.Errorf("phase = %v, want %s", body["phase"], PhaseHandover)
	}
	if got := body["reported_to_arr"].(map[string]interface{})["status_name"]; got != "queued" {
		t.Errorf("the *arr is told %v, want queued", got)
	}
}

// TestStopDoesNotRaceStart: main stops the UI from another goroutine than the
// one serving it, possibly before it has started. Meaningful under -race.
func TestStopDoesNotRaceStart(t *testing.T) {
	cfg := &config.Config{TargetDir: "/downloads", UIListenAddr: "127.0.0.1:0"}
	src := &fakeSource{}
	s := New(cfg, &fakeAccount{}, src, server.New(cfg, nil, src))

	done := make(chan error, 1)
	go func() { done <- s.Start() }()
	s.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start returned %v after Stop", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after Stop")
	}
}

// TestPhaseAgreesWithWhatTheArrIsTold covers the cases where plundrio's own
// state alone would name a different phase from the status the *arr gets.
func TestPhaseAgreesWithWhatTheArrIsTold(t *testing.T) {
	quiet := download.NewTransferContext(4, 1, download.TransferLifecycleDownloading)
	quiet.SetTotalSize(1000)
	quiet.AddDownloadedBytes(400)
	quiet.MarkProgress(time.Now().Add(-2 * download.StallAfter))

	src := &fakeSource{
		transfers: []*putio.Transfer{
			{ID: 1, Name: "Assembling", Status: "COMPLETING", PercentDone: 99, Size: 1000},
			{ID: 2, Name: "Preparing", Status: "PREPARING_DOWNLOAD", Size: 1000},
			{ID: 3, Name: "Removal pending", Status: "COMPLETED", PercentDone: 100, Size: 1000},
			{ID: 4, Name: "Gone quiet", Status: "COMPLETED", PercentDone: 100, Size: 1000},
			{ID: 5, Name: "Fetching", Status: "DOWNLOADING", PercentDone: 40, Size: 1000},
		},
		contexts: map[int64]*download.TransferContext{4: quiet},
		removal:  map[int64]bool{3: true},
	}
	s := newTestServer(src, &fakeAccount{})

	want := map[float64]string{1: PhaseQueued, 2: PhaseQueued, 3: PhaseRemoving, 4: PhaseHandover, 5: PhaseFetching}
	_, body := get(t, s, "/api/v1/transfers")
	for _, item := range body["transfers"].([]interface{}) {
		view := item.(map[string]interface{})
		id := view["id"].(float64)
		if view["phase"] != want[id] {
			t.Errorf("%v: phase = %v, want %s (the *arr is told %v)", view["name"], view["phase"], want[id],
				view["reported_to_arr"].(map[string]interface{})["status_name"])
		}
	}
}

// TestReviewHoldIsItsOwnPhase: a transfer whose put.io source vanished with no
// proof of a local copy needs a person. It must not read as failed, done or
// downloading, in the API or in what the *arr is told.
func TestReviewHoldIsItsOwnPhase(t *testing.T) {
	src := &fakeSource{
		transfers: []*putio.Transfer{
			{ID: 1, Name: "Held", Status: "COMPLETED", PercentDone: 100, Size: 1000},
			{ID: 2, Name: "Held before restore", Status: "COMPLETED", PercentDone: 100, Size: 1000},
		},
		contexts: map[int64]*download.TransferContext{1: localCtx(download.TransferLifecycleNeedsReview, 1000, 0)},
		review:   map[int64]bool{2: true},
	}
	s := newTestServer(src, &fakeAccount{})

	_, body := get(t, s, "/api/v1/transfers")
	for _, item := range body["transfers"].([]interface{}) {
		view := item.(map[string]interface{})
		if view["phase"] != PhaseReview {
			t.Errorf("transfer %v phase = %v, want %s", view["id"], view["phase"], PhaseReview)
		}
		reported := view["reported_to_arr"].(map[string]interface{})
		if reported["status_name"] != "stopped" || reported["finished"] != false {
			t.Errorf("transfer %v reported = %v, want stopped and not finished", view["id"], reported)
		}
	}
}

// TestProcessedIsReportedFinished: once the local copy is done and put.io is
// cleaned up, the *arr is told the torrent may be removed, which is how it
// knows to import and send torrent-remove.
func TestProcessedIsReportedFinished(t *testing.T) {
	src := &fakeSource{
		transfers: []*putio.Transfer{{ID: 1, Name: "Film", Status: "COMPLETED", PercentDone: 100, Size: 1000}},
		contexts:  map[int64]*download.TransferContext{1: localCtx(download.TransferLifecycleProcessed, 1000, 1000)},
	}
	s := newTestServer(src, &fakeAccount{})

	_, body := get(t, s, "/api/v1/transfers/1")
	if body["phase"] != PhaseDone {
		t.Errorf("phase = %v, want %s", body["phase"], PhaseDone)
	}
	reported := body["reported_to_arr"].(map[string]interface{})
	if reported["finished"] != true || reported["status_name"] != "seeding" || reported["left_until_done"].(float64) != 0 {
		t.Errorf("reported = %v, want seeding, finished, nothing left", reported)
	}
}

func TestTransfersEndpoint(t *testing.T) {
	src := &fakeSource{
		transfers: []*putio.Transfer{
			{ID: 2, Name: "Second", Status: "DOWNLOADING", PercentDone: 40, Size: 1000},
			{ID: 1, Name: "First", Status: "SEEDING", PercentDone: 100, Size: 2000},
		},
		contexts:   map[int64]*download.TransferContext{1: localCtx(download.TransferLifecycleDownloading, 2000, 1000)},
		categories: map[int64]string{1: "movies"},
	}
	s := newTestServer(src, &fakeAccount{})

	rec, body := get(t, s, "/api/v1/transfers")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if body["count"].(float64) != 2 {
		t.Errorf("count = %v, want 2", body["count"])
	}

	list := body["transfers"].([]interface{})
	first := list[0].(map[string]interface{})
	if first["id"].(float64) != 1 {
		t.Errorf("transfers are not sorted by id; first is %v", first["id"])
	}
	if first["phase"] != PhaseDownloading {
		t.Errorf("phase = %v, want %s", first["phase"], PhaseDownloading)
	}
	if first["category"] != "movies" {
		t.Errorf("category = %v, want movies", first["category"])
	}
	// put.io done (50%) plus half the local download (25%).
	if got := first["overall_percent"].(float64); got < 74.9 || got > 75.1 {
		t.Errorf("overall_percent = %v, want 75", got)
	}

	second := list[1].(map[string]interface{})
	if second["phase"] != PhaseFetching {
		t.Errorf("phase = %v, want %s", second["phase"], PhaseFetching)
	}
	if second["local"] != nil {
		t.Errorf("local = %v, want null before the local phase starts", second["local"])
	}
}

// TestReportedViewMatchesOverall is the API-level guard for the consistency
// rule in server/progress.go. The UI shows these two side by side precisely so
// a divergence is visible; this asserts they cannot diverge in the first place.
func TestReportedViewMatchesOverall(t *testing.T) {
	cases := []struct {
		name     string
		transfer *putio.Transfer
		ctx      *download.TransferContext
	}{
		{"fetching", &putio.Transfer{ID: 1, Status: "DOWNLOADING", PercentDone: 37, Size: 20270}, nil},
		{"handover", &putio.Transfer{ID: 1, Status: "SEEDING", PercentDone: 100, Size: 20270}, nil},
		{"local start", &putio.Transfer{ID: 1, Status: "SEEDING", PercentDone: 100, Size: 20270},
			localCtx(download.TransferLifecycleDownloading, 19174, 0)},
		{"local mid", &putio.Transfer{ID: 1, Status: "SEEDING", PercentDone: 100, Size: 20270},
			localCtx(download.TransferLifecycleDownloading, 19174, 9028)},
		{"processed", &putio.Transfer{ID: 1, Status: "SEEDING", PercentDone: 100, Size: 20270},
			localCtx(download.TransferLifecycleProcessed, 19174, 19174)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := &fakeSource{transfers: []*putio.Transfer{tc.transfer}}
			if tc.ctx != nil {
				src.contexts = map[int64]*download.TransferContext{1: tc.ctx}
			}
			s := newTestServer(src, &fakeAccount{})

			_, body := get(t, s, "/api/v1/transfers/1")
			overall := body["overall_percent"].(float64)
			reported := body["reported_to_arr"].(map[string]interface{})
			left := reported["left_until_done"].(float64)

			size := float64(tc.transfer.Size)
			fromBytes := (size - left) / size * 100

			// One byte of integer rounding is the whole allowance.
			if diff := fromBytes - overall; diff > 100/size+1e-6 || diff < -(100/size+1e-6) {
				t.Errorf("the *arr would compute %.4f%% from bytes but the API reports %.4f%%",
					fromBytes, overall)
			}
		})
	}
}

func TestTransferNotFound(t *testing.T) {
	s := newTestServer(&fakeSource{}, &fakeAccount{})

	rec, body := get(t, s, "/api/v1/transfers/999")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if body["error"] == nil {
		t.Error("404 response carries no error message")
	}

	rec, _ = get(t, s, "/api/v1/transfers/not-a-number")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 for a non-numeric id", rec.Code)
	}
}

// TestStalledIsReported covers the signal the Transmission view cannot carry:
// a download that is nominally in progress but receiving nothing.
//
// A freshly started download must NOT be flagged. The sliding rate window
// reports zero speed until it has some history, so a naive "speed == 0" test
// would mark every healthy download stalled the instant it began.
func TestStalledIsReported(t *testing.T) {
	fresh := localCtx(download.TransferLifecycleDownloading, 20000, 5000)
	src := &fakeSource{
		transfers: []*putio.Transfer{{ID: 1, Name: "Film", Status: "SEEDING", PercentDone: 100, Size: 20000}},
		contexts:  map[int64]*download.TransferContext{1: fresh},
	}
	s := newTestServer(src, &fakeAccount{})

	_, body := get(t, s, "/api/v1/transfers/1")
	local := body["local"].(map[string]interface{})
	if local["stalled"].(bool) {
		t.Error("a download that just started was reported as stalled")
	}
	if local["last_progress_at"] == nil {
		t.Error("last_progress_at is null after bytes arrived")
	}

	_, health := get(t, s, "/api/v1/health")
	if health["stalled"].(float64) != 0 {
		t.Errorf("health reports %v stalled, want 0", health["stalled"])
	}
}

// TestStallDetectionUsesElapsedTime pins the rule down at the source, where
// the clock can be reasoned about without sleeping in a test.
func TestStallDetectionUsesElapsedTime(t *testing.T) {
	ctx := localCtx(download.TransferLifecycleDownloading, 20000, 5000)
	if ctx.IsStalled() {
		t.Error("stalled immediately after bytes arrived")
	}

	// A completed download is not stalled, however long it sits.
	done := localCtx(download.TransferLifecycleDownloading, 20000, 20000)
	if done.IsStalled() {
		t.Error("a fully downloaded transfer was reported as stalled")
	}

	// Neither is one that is not downloading at all.
	processed := localCtx(download.TransferLifecycleProcessed, 20000, 20000)
	if processed.IsStalled() {
		t.Error("a processed transfer was reported as stalled")
	}
}

func TestAccountEndpoint(t *testing.T) {
	acct := &fakeAccount{info: &putio.AccountInfo{Username: "tyler"}}
	acct.info.Disk.Size = 1000
	acct.info.Disk.Used = 250
	acct.info.Disk.Avail = 750

	s := newTestServer(&fakeSource{}, acct)
	rec, body := get(t, s, "/api/v1/account")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if body["username"] != "tyler" {
		t.Errorf("username = %v", body["username"])
	}
	if body["disk_used_percent"].(float64) != 25 {
		t.Errorf("disk_used_percent = %v, want 25", body["disk_used_percent"])
	}
}

// TestAccountFailureIsUpstream: a put.io outage is not this service being
// broken, and reporting 500 would send a future debugger looking in the wrong
// place.
func TestAccountFailureIsUpstream(t *testing.T) {
	s := newTestServer(&fakeSource{}, &fakeAccount{err: errors.New("put.io timeout")})
	rec, body := get(t, s, "/api/v1/account")

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(body["error"].(string), "put.io") {
		t.Errorf("error = %v, want it to name put.io", body["error"])
	}
}

func TestHealthEndpoint(t *testing.T) {
	src := &fakeSource{
		transfers: []*putio.Transfer{
			{ID: 1, Status: "DOWNLOADING", PercentDone: 10, Size: 100},
			{ID: 2, Status: "SEEDING", PercentDone: 100, Size: 100},
		},
	}
	s := newTestServer(src, &fakeAccount{})

	rec, body := get(t, s, "/api/v1/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if body["transfers_total"].(float64) != 2 {
		t.Errorf("transfers_total = %v, want 2", body["transfers_total"])
	}
	byPhase := body["transfers_by_phase"].(map[string]interface{})
	if byPhase[PhaseFetching].(float64) != 1 || byPhase[PhaseHandover].(float64) != 1 {
		t.Errorf("transfers_by_phase = %v", byPhase)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	src := &fakeSource{
		transfers: []*putio.Transfer{{ID: 1, Name: "Film", Status: "SEEDING", PercentDone: 100, Size: 1000}},
		contexts:  map[int64]*download.TransferContext{1: localCtx(download.TransferLifecycleDownloading, 1000, 500)},
	}
	s := newTestServer(src, &fakeAccount{})

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	out := rec.Body.String()
	for _, want := range []string{
		"# TYPE plundrio_transfers gauge",
		`plundrio_transfers{phase="downloading"} 1`,
		"plundrio_transfer_percent{id=\"1\",name=\"Film\"} 75.00",
		"plundrio_stalled_transfers 0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output missing %q\n%s", want, out)
		}
	}
}

func TestUIIsServed(t *testing.T) {
	s := newTestServer(&fakeSource{}, &fakeAccount{})

	// Unknown paths fall through to index.html so the UI can add client-side
	// routes without a server change.
	for _, path := range []string{"/", "/some/client/route"} {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "plundrio") {
			t.Errorf("GET %s did not serve the UI", path)
		}
	}

	// http.FileServer canonicalises /index.html to /. Asserted rather than
	// worked around, so a future change to the asset handler is noticed.
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/index.html", nil))
	if rec.Code != http.StatusMovedPermanently {
		t.Errorf("GET /index.html = %d, want a 301 to /", rec.Code)
	}
}

// TestAPIIsReadOnly guards the design rule in the package comment. A debugging
// surface that can also mutate transfers is a liability, and this endpoint has
// no authentication.
func TestAPIIsReadOnly(t *testing.T) {
	s := newTestServer(&fakeSource{}, &fakeAccount{})

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		for _, path := range []string{"/api/v1/transfers", "/api/v1/transfers/1", "/api/v1/account"} {
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code == http.StatusOK {
				t.Errorf("%s %s returned 200; the API must be read-only", method, path)
			}
		}
	}
}

// TestAgreeWithReported pins each rule that brings a phase into line with
// the status the *arr is told, including the ones plundrio's own state
// already settles in the endpoint tests.
func TestAgreeWithReported(t *testing.T) {
	stoppedErr := server.ReportedProgress{Status: 0, Error: "list local files: bad manifest"}
	waiting := server.ReportedProgress{Status: 3}
	cases := []struct {
		phase    string
		reported server.ReportedProgress
		want     string
	}{
		{PhaseDownloading, waiting, PhaseHandover},   // held above the real count
		{PhaseFetching, waiting, PhaseQueued},        // put.io retrying, held
		{PhaseDone, stoppedErr, PhaseFailed},         // a bad file list on a finished transfer
		{PhaseHandover, stoppedErr, PhaseFailed},     // a bad file list with no context
		{PhaseCancelled, stoppedErr, PhaseCancelled}, // already says what it is
		{PhaseReview, stoppedErr, PhaseReview},       // a person must look, not a failure
		{PhaseRemoving, stoppedErr, PhaseRemoving},   // every torrent-remove passes here
		{PhaseDownloading, server.ReportedProgress{Status: 4}, PhaseDownloading},
	}
	for _, c := range cases {
		if got := agreeWithReported(c.phase, c.reported); got != c.want {
			t.Errorf("agreeWithReported(%s, %+v) = %s, want %s", c.phase, c.reported, got, c.want)
		}
	}
}
