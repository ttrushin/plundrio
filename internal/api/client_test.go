package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/elsbrock/go-putio"
	"golang.org/x/oauth2"
)

func TestTransferRootNotFoundIsDistinctFromMissingChild(t *testing.T) {
	for _, missingRoot := range []bool{true, false} {
		t.Run(fmt.Sprint(missingRoot), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !missingRoot && r.URL.Path == "/v2/files/500" {
					fmt.Fprint(w, `{"status":"OK","file":{"id":500,"name":"Book","content_type":"application/x-directory","file_type":"FOLDER"}}`)
					return
				}
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"status":"ERROR","error_type":"NotFound","error_message":"missing"}`)
			}))
			defer srv.Close()
			client := putio.NewClient(srv.Client())
			client.BaseURL, _ = url.Parse(srv.URL)
			_, err := (&Client{client: client}).GetAllTransferFiles(context.Background(), 500)
			var rootErr *TransferSourceNotFoundError
			if err == nil || errors.As(err, &rootErr) != missingRoot {
				t.Fatalf("root missing=%v, got %v", missingRoot, err)
			}
			var response *putio.ErrorResponse
			if !errors.As(err, &response) || response.Type != "NotFound" {
				t.Fatalf("must retain underlying API error: %v", err)
			}
		})
	}
}

func TestIsNotFoundUnwrapsClientErrors(t *testing.T) {
	notFound := &putio.ErrorResponse{Type: "NotFound"}

	if !IsNotFound(notFound) {
		t.Fatal("expected direct Put.io NotFound error to be recognized")
	}
	if !IsNotFound(fmt.Errorf("get transfer files: %w", notFound)) {
		t.Fatal("expected wrapped Put.io NotFound error to be recognized")
	}
	if !IsNotFound(fmt.Errorf("process transfer: %w", fmt.Errorf("get transfer files: %w", notFound))) {
		t.Fatal("expected doubly wrapped Put.io NotFound error to be recognized")
	}
	if IsNotFound(&putio.ErrorResponse{Type: "Other"}) {
		t.Fatal("did not expect a different Put.io error type to match")
	}
	if IsNotFound(errors.New("not found")) {
		t.Fatal("did not expect an unrelated error to match")
	}
}

// recordingPutio stands in for put.io and records every path it is asked for,
// along with the form values that came with it.
type recordingPutio struct {
	mu    sync.Mutex
	calls []string
	forms []url.Values
}

func (r *recordingPutio) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	_ = req.ParseForm()
	r.mu.Lock()
	r.calls = append(r.calls, req.URL.Path)
	r.forms = append(r.forms, req.PostForm)
	r.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"OK"}`))
}

func (r *recordingPutio) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// newTestClient points a real Client at a stub put.io.
func newTestClient(t *testing.T, handler http.Handler) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	base, err := url.Parse(srv.URL + "/")
	if err != nil {
		t.Fatalf("parse stub URL: %v", err)
	}

	oauthClient := oauth2.NewClient(context.Background(),
		oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	pc := putio.NewClient(oauthClient)
	pc.BaseURL = base

	return &Client{client: pc}
}

// TestDeleteTransferAlsoRemovesTheRecord is the regression guard on the bug
// that let finished transfers pile up: cancel stops a running transfer but
// leaves a finished one on put.io's list as COMPLETED, and plundrio mirrors
// that list straight to the *arr. Cancelling without removing is the bug.
func TestDeleteTransferAlsoRemovesTheRecord(t *testing.T) {
	stub := &recordingPutio{}
	c := newTestClient(t, stub)

	if err := c.DeleteTransfer(context.Background(), 107796244); err != nil {
		t.Fatalf("DeleteTransfer: %v", err)
	}

	paths := stub.paths()
	var sawCancel, sawRemove bool
	for _, p := range paths {
		switch p {
		case "/v2/transfers/cancel":
			sawCancel = true
		case "/v2/transfers/remove":
			sawRemove = true
		}
	}
	if !sawCancel {
		t.Errorf("no cancel call; a running transfer must stop before it is forgotten. got %v", paths)
	}
	if !sawRemove {
		t.Fatalf("DeleteTransfer never called transfers/remove — a finished transfer "+
			"would stay on put.io's list as COMPLETED and keep being reported to "+
			"the *arr. got %v", paths)
	}

	stub.mu.Lock()
	defer stub.mu.Unlock()
	for i, p := range stub.calls {
		if p != "/v2/transfers/remove" {
			continue
		}
		if got := stub.forms[i].Get("transfer_ids"); got != "107796244" {
			t.Errorf("remove sent transfer_ids=%q, want the one explicit id", got)
		}
	}
}

// TestDeleteTransferRefusesNonPositiveIDs guards a catastrophic input.
// put.io's remove takes a LIST of ids and an empty list is unscoped, so an
// id that never got filled in must never reach the wire.
func TestDeleteTransferRefusesNonPositiveIDs(t *testing.T) {
	for _, id := range []int64{0, -1} {
		stub := &recordingPutio{}
		c := newTestClient(t, stub)

		err := c.DeleteTransfer(context.Background(), id)
		if err == nil {
			t.Fatalf("DeleteTransfer(%d) returned no error; a zero or negative id "+
				"must be refused before it reaches put.io", id)
		}
		if !strings.Contains(err.Error(), "refusing") {
			t.Errorf("DeleteTransfer(%d) error = %v, want a refusal", id, err)
		}
		if calls := stub.paths(); len(calls) != 0 {
			t.Fatalf("DeleteTransfer(%d) reached put.io: %v", id, calls)
		}
	}
}

// TestDeleteTransferSucceedsWhenOnlyCancelFails: put.io refuses to cancel a
// transfer that has already finished, and the remove that follows is what
// matters. A cancel error alone must not fail the removal, or every
// torrent-remove of a finished item would read as failed.
func TestDeleteTransferSucceedsWhenOnlyCancelFails(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v2/transfers/cancel" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":"ERROR","error_type":"BadRequest","error_message":"finished"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"OK"}`))
	}))
	if err := c.DeleteTransfer(context.Background(), 107796244); err != nil {
		t.Errorf("DeleteTransfer = %v; the record was removed, so the cancel error must not count", err)
	}
}
