package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	drainTimeout  = 5 * time.Second
	fileOpTimeout = 45 * time.Second
)

// drainer lets a stopping server finish file operations but not wait on open streams and downloads
type drainer struct {
	stopping context.Context
	fileOps  atomic.Int64
}

func (d *drainer) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(d.stopping, cancel)()
			r = r.WithContext(ctx)
		case !strings.HasPrefix(r.URL.Path, "/api/upload"):
			// Uploads resume after a restart; a cut-off move or restore does not
			d.fileOps.Add(1)
			defer d.fileOps.Add(-1)
		}
		next.ServeHTTP(w, r)
	})
}

func (d *drainer) shutdown(srv *http.Server) {
	slog.Info("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	if srv.Shutdown(ctx) == nil {
		return
	}
	deadline := time.Now().Add(fileOpTimeout)
	for d.fileOps.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if n := d.fileOps.Load(); n > 0 {
		slog.Warn("stopping with file operations still running", "count", n)
	}
	srv.Close()
}
