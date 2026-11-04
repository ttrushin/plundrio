package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
)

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
		{"503", errors.New("bad response: 503 Service Unavailable"), true},

		// Must stay permanent.
		{"nil", nil, false},
		{"404", errors.New("bad response: 404 Not Found"), false},
		{"403", errors.New("bad response: 403 Forbidden"), false},
		{"no space", errors.New("write /volume1/media: no space left on device"), false},
		{"cancelled", &DownloadError{Type: "DownloadCancelled"}, false},
		// A context deadline or cancel is deliberate, never a network fault.
		{"deadline exceeded", context.DeadlineExceeded, false},
	}
	for _, c := range cases {
		if got := isTransientError(c.err); got != c.want {
			t.Errorf("isTransientError(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}
