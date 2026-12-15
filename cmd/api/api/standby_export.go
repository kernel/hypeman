package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/logger"
	mw "github.com/kernel/hypeman/lib/middleware"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/standbyarchive"
)

type standbyExportAuditKey struct{}

type standbyExportAudit struct {
	logger   *slog.Logger
	peerAddr string
}

// StandbyExportAuditContext captures the socket peer before RealIP rewrites the
// address. The access logger keeps audit records out of guest instance logs.
func StandbyExportAuditContext(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && chi.RouteContext(r.Context()).RoutePattern() == "/instances/{id}/export" {
				ctx := context.WithValue(r.Context(), standbyExportAuditKey{}, standbyExportAudit{log, r.RemoteAddr})
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (s *ApiService) ExportInstance(ctx context.Context, req oapi.ExportInstanceRequestObject) (oapi.ExportInstanceResponseObject, error) {
	id := req.Id
	if instance := mw.GetResolvedInstance[instances.Instance](ctx); instance != nil {
		id = instance.Id
	}
	return standbyExportResponse{ctx: ctx, id: id, manager: s.InstanceManager}, nil
}

type standbyExportResponse struct {
	ctx     context.Context
	id      string
	manager instances.Manager
}

func (r standbyExportResponse) VisitExportInstanceResponse(w http.ResponseWriter) error {
	started := false
	start := time.Now()
	body := &exportBodyWriter{Writer: w}
	outcome := "failed"
	if audit, ok := r.ctx.Value(standbyExportAuditKey{}).(standbyExportAudit); ok {
		defer func() {
			audit.logger.InfoContext(r.ctx, "standby export audit",
				"token_subject", mw.GetUserIDFromContext(r.ctx), "peer_addr", audit.peerAddr,
				"instance_id", r.id, "bytes", body.bytes, "duration_ms", time.Since(start).Milliseconds(), "outcome", outcome)
		}()
	}
	err := r.manager.ExportStandby(r.ctx, r.id, func(ctx context.Context, write instances.StandbyStream) error {
		controller := http.NewResponseController(w)
		var stop func() bool
		done := make(chan struct{})
		defer func() {
			if stop != nil && !stop() {
				<-done
			}
		}()
		err := write(body, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			stop = context.AfterFunc(ctx, func() {
				defer close(done)
				// Break a write that the peer has stopped reading. This also ends
				// the connection's writes, so no trailer can follow a cancellation.
				_ = controller.SetWriteDeadline(time.Now())
			})
			w.Header().Set("Content-Type", standbyarchive.MediaType)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Trailer", standbyarchive.StatusTrailer)
			w.WriteHeader(http.StatusOK)
			started = true
			return controller.Flush()
		})
		if err == nil {
			err = controller.Flush()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Only a completed stream carries the trailer. A canceled stream breaks the
		// connection, so its body also ends without the terminating chunk.
		if started && err == nil {
			w.Header().Set(standbyarchive.StatusTrailer, "complete")
		}
		return err
	})
	switch {
	case err == nil:
		outcome = "completed"
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		outcome = "canceled"
	case errors.Is(err, instances.ErrNotFound), errors.Is(err, instances.ErrInvalidState):
		outcome = "rejected"
	}
	if started {
		if !errors.Is(err, context.Canceled) {
			logger.FromContext(r.ctx).WarnContext(r.ctx, "standby export interrupted", "instance_id", r.id, "error", err)
		}
		return nil
	}
	switch {
	case errors.Is(err, instances.ErrNotFound):
		return (oapi.ExportInstance404JSONResponse{Code: "not_found", Message: "instance not found"}).VisitExportInstanceResponse(w)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, instances.ErrInvalidState):
		return (oapi.ExportInstance409JSONResponse{Code: "conflict", Message: err.Error()}).VisitExportInstanceResponse(w)
	default:
		logger.FromContext(r.ctx).ErrorContext(r.ctx, "standby export failed", "instance_id", r.id, "error", err)
		return (oapi.ExportInstance500JSONResponse{Code: "internal_error", Message: "standby export failed"}).VisitExportInstanceResponse(w)
	}
}

type exportBodyWriter struct {
	io.Writer
	bytes int64
}

func (w *exportBodyWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.bytes += int64(n)
	return n, err
}
