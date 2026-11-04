package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	grab "github.com/cavaliergopher/grab/v3"
	"github.com/elsbrock/go-putio"
)

// putioAPIError is how go-putio reports put.io's API answering with a status.
func putioAPIError(code int) error {
	return &putio.ErrorResponse{Response: &http.Response{StatusCode: code, Request: &http.Request{Method: http.MethodGet}}}
}

// The failure that stranded six films on 2026-08-30. Put.io's signed
// download URLs expire on an hourly boundary, so a long fetch is cut
// mid-stream and grab surfaces `unexpected EOF`. It was classified
// permanent, so downloadWithRetry gave up on attempt 1; the transfer froze,
// its reported byte count stopped moving, and Decluttarr removed and
// blocklisted each one after two hours of apparent zero progress.
func TestUnexpectedEOFIsTransient(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		// The real one, exactly as grab wraps it.
		{"wrapped unexpected EOF", fmt.Errorf("download failed: %w", io.ErrUnexpectedEOF), true},
		{"bare unexpected EOF", io.ErrUnexpectedEOF, true},
		{"plain EOF", io.EOF, true},
		{"text-only unexpected EOF", errors.New("download failed: unexpected EOF"), true},

		// Wrapped, which is why exact string equality never fired.
		{"connection reset by peer", errors.New(
			"read tcp 10.0.60.9:53344->1.2.3.4:443: read: connection reset by peer"), true},
		{"connection refused", errors.New("dial tcp 1.2.3.4:443: connect: connection refused"), true},
		{"i/o timeout", errors.New("read tcp: i/o timeout"), true},
		{"broken pipe", errors.New("write tcp: broken pipe"), true},
		{"tls handshake timeout", errors.New("net/http: TLS handshake timeout"), true},
		{"no such host", errors.New("dial tcp: lookup api.put.io: no such host"), true},

		{"net.Error timeout", &net.DNSError{IsTimeout: true}, true},
		{"server closed idle connection", errors.New("http: server closed idle connection"), true},
		{"http2 stream error", errors.New("http2: stream error: stream ID 3; INTERNAL_ERROR"), true},

		{"429", errors.New("bad response: 429 Too Many Requests"), true},

		// put.io's API, wrapped the way GetDownloadURL and downloadFile wrap it.
		{"put.io API 429", fmt.Errorf("failed to get download URL: %w", fmt.Errorf("get download URL: %w", putioAPIError(429))), true},
		{"put.io API 500", fmt.Errorf("failed to get download URL: %w", putioAPIError(500)), true},
		{"put.io API 502", fmt.Errorf("failed to get download URL: %w", putioAPIError(502)), true},
		{"put.io API 503", fmt.Errorf("failed to get download URL: %w", putioAPIError(503)), true},
		{"put.io API 404", fmt.Errorf("failed to get download URL: %w", putioAPIError(404)), false},
		{"put.io API 401", fmt.Errorf("failed to get download URL: %w", putioAPIError(401)), false},

		// The file server, as grab reports its status.
		{"file server 500", fmt.Errorf("download failed: %w", grab.StatusCodeError(500)), true},
		{"file server 408", fmt.Errorf("download failed: %w", grab.StatusCodeError(408)), true},
		{"file server 522", fmt.Errorf("download failed: %w", grab.StatusCodeError(522)), true},
		{"file server 404", fmt.Errorf("download failed: %w", grab.StatusCodeError(404)), false},
		{"file server 403", fmt.Errorf("download failed: %w", grab.StatusCodeError(403)), false},

		// The network layer and DNS, as the standard library reports them.
		{"network unreachable", fmt.Errorf("get download URL: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: network is unreachable")}), true},
		{"no route to host", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: no route to host")}, true},
		{"DNS server misbehaving", &net.DNSError{Err: "server misbehaving", Name: "api.put.io", IsTemporary: true}, true},
		{"503", errors.New("bad response: 503 Service Unavailable"), true},

		// Must stay permanent.
		{"nil", nil, false},
		{"404", errors.New("bad response: 404 Not Found"), false},
		{"403", errors.New("bad response: 403 Forbidden"), false},
		{"no space", errors.New("write /volume1/media: no space left on device"), false},
		{"cancelled", &DownloadError{Type: "DownloadCancelled"}, false},
		// A cancel is deliberate; a deadline only ever comes from an HTTP
		// timeout here, which is a network fault.
		{"cancelled context", fmt.Errorf("download failed: %w", context.Canceled), false},
		{"deadline exceeded", context.DeadlineExceeded, true},
	}
	for _, c := range cases {
		if got := isTransientError(c.err); got != c.want {
			t.Errorf("isTransientError(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestRealTimeoutsAreTransient uses the real error values, not strings:
// a server that holds its headers past ResponseHeaderTimeout through the
// download path, and an HTTP client timeout like go-putio's 30 s default.
// Both match context.DeadlineExceeded in Go 1.27, which once made them
// permanent and failed the whole transfer on one slow answer.
func TestRealTimeoutsAreTransient(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()

	m := newDownloadManager(t, slow.URL)
	m.dlConfig.DownloadHeaderTimeout = 50 * time.Millisecond
	startTransfer(t, m, 1000)
	err := m.downloadFile(newDownloadState(1, 10, "movie.mkv"))
	if err == nil {
		t.Fatal("expected a header timeout")
	}
	if !isTransientError(err) {
		t.Errorf("header timeout %q classified permanent", err)
	}

	client := &http.Client{Timeout: 50 * time.Millisecond}
	_, err = client.Get(slow.URL)
	if err == nil {
		t.Fatal("expected a client timeout")
	}
	if !isTransientError(fmt.Errorf("get download URL: %w", err)) {
		t.Errorf("client timeout %q classified permanent", err)
	}
}
