// Package webui serves plundrio's read-only status API and browser UI.
//
// # Why this exists
//
// plundrio speaks Transmission RPC to Radarr and Sonarr, and that protocol
// cannot express what actually happens here. A put.io transfer runs in two
// sequential phases — put.io fetching from the swarm, then plundrio pulling
// the file to local disk — and Transmission has one progress number and one
// speed for both. Everything downstream (the *arr queue, Decluttarr's
// remove_slow) therefore reasons about a flattened picture.
//
// plundrio already tracks the real thing internally: per-transfer phase, local
// speed, local ETA, byte totals, file counts. Before this package all of it
// died at the RPC boundary. The API publishes it, and the UI renders it.
//
// # Design rules
//
//   - READ ONLY. Nothing here mutates a transfer. The RPC server owns
//     mutation, and a debugging surface that can also break things is a
//     liability. If you add a write endpoint, it needs authentication first
//     and this comment updated.
//   - It listens on its OWN port, separate from the Transmission RPC port,
//     so exposing the UI never exposes the RPC.
//   - It shows what the *arr is told alongside what plundrio knows. The
//     2026-08-28 progress bug was invisible in plundrio's logs because
//     nothing surfaced the reported view; see server.Server.Reported.
//   - Assets are embedded, so the binary stays self-contained and the
//     container needs no extra mount.
//
// # Access
//
// The listener binds wherever PLDR_UI_LISTEN says. It has NO authentication,
// so it must not be bound to a LAN-reachable address. In this deployment it is
// fronted by Tailscale Serve and reachable only over the tailnet.
package webui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/elsbrock/go-putio"
	"github.com/elsbrock/plundrio/internal/config"
	"github.com/elsbrock/plundrio/internal/download"
	"github.com/elsbrock/plundrio/internal/log"
	"github.com/elsbrock/plundrio/internal/server"
)

// AccountClient is the put.io surface the API needs. Kept minimal so tests can
// fake it without a put.io account.
type AccountClient interface {
	GetAccountInfo(ctx context.Context) (*putio.AccountInfo, error)
}

// TransferSource is the download-manager surface the API needs.
type TransferSource interface {
	GetTransfers() []*putio.Transfer
	GetTransferContext(transferID int64) (*download.TransferContext, bool)
	GetCategory(transferID int64) string
	NeedsReview(transferID int64) bool
	RemovalPending(transferID int64) bool
}

// Reporter is the RPC server surface the API needs: what torrent-get tells an
// *arr about a transfer.
type Reporter interface {
	Reported(t *putio.Transfer) server.ReportedProgress
}

// Server serves the status API and UI.
type Server struct {
	cfg       *config.Config
	client    AccountClient
	transfers TransferSource
	reporter  Reporter
	srv       *http.Server
	startedAt time.Time
}

// New creates a web UI server. It does not listen until Start is called.
func New(cfg *config.Config, client AccountClient, transfers TransferSource, reporter Reporter) *Server {
	s := &Server{
		cfg:       cfg,
		client:    client,
		transfers: transfers,
		reporter:  reporter,
		startedAt: time.Now(),
	}
	// Built here, not in Start, so Stop on another goroutine never races it.
	s.srv = &http.Server{
		Addr:              cfg.UIListenAddr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

// Handler builds the route table. Exported so tests can exercise every
// endpoint through httptest without binding a port.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/v1/transfers", s.handleTransfers)
	mux.HandleFunc("GET /api/v1/transfers/{id}", s.handleTransfer)
	mux.HandleFunc("GET /api/v1/account", s.handleAccount)
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.Handle("GET /", assetHandler())

	return withRequestLogging(mux)
}

// Start begins listening. It blocks until the server stops.
func (s *Server) Start() error {
	log.Info("webui").
		Str("addr", s.cfg.UIListenAddr).
		Msg("Starting status API and UI")

	if err := s.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Stop shuts the server down gracefully.
func (s *Server) Stop() {
	if s.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.srv.Shutdown(ctx); err != nil {
		log.Warn("webui").Err(err).Msg("Web UI shutdown did not complete cleanly")
	}
}

// writeJSON renders v as indented JSON. Indented on purpose: this API is read
// by people with curl at least as often as by programs.
func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		log.Warn("webui").Err(err).Msg("Failed to write JSON response")
	}
}

// writeError renders a machine-readable error.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// withRequestLogging logs at debug level only. The UI polls every couple of
// seconds, and logging that at info would bury the download progress lines
// that matter.
func withRequestLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Debug("webui").
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Dur("duration", time.Since(start)).
			Msg("Request served")
	})
}
