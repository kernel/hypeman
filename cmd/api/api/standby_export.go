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
	logger     *slog.Logger
	peerAddr   string
	clientCert string
}

// StandbyExportHandler serves GET /instances/{id}/export on the peering
// listener, where TLS terminates in hypeman and the client certificate has been
// verified. It records one audit line per export on log, the access logger, so
// audit records stay out of guest instance logs.
func (s *ApiService) StandbyExportHandler(log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		audit := standbyExportAudit{logger: log, peerAddr: r.RemoteAddr}
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			audit.clientCert = r.TLS.PeerCertificates[0].Subject.String()
		}
		ctx := context.WithValue(r.Context(), standbyExportAuditKey{}, audit)
		resp, err := s.ExportInstance(ctx, oapi.ExportInstanceRequestObject{Id: chi.URLParam(r, "id")})
		if err == nil {
			err = resp.VisitExportInstanceResponse(w)
		}
		if err != nil {
			logger.FromContext(ctx).ErrorContext(ctx, "standby export response failed", "error", err)
		}
	}
}

// ExportInstance answers 404 on the main API listener. Exports are served only by
// StandbyExportHandler, which requires a peer client certificate.
func (s *ApiService) ExportInstance(ctx context.Context, req oapi.ExportInstanceRequestObject) (oapi.ExportInstanceResponseObject, error) {
	if _, ok := ctx.Value(standbyExportAuditKey{}).(standbyExportAudit); !ok {
		return oapi.ExportInstance404JSONResponse{Code: "not_found", Message: "standby export is served only on the peering listener"}, nil
	}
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
	audit := r.ctx.Value(standbyExportAuditKey{}).(standbyExportAudit)
	defer func() {
		audit.logger.InfoContext(r.ctx, "standby export audit",
			"token_subject", mw.GetUserIDFromContext(r.ctx), "client_cert", audit.clientCert, "peer_addr", audit.peerAddr,
			"instance_id", r.id, "bytes", body.bytes, "duration_ms", time.Since(start).Milliseconds(), "outcome", outcome)
	}()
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
	case errors.Is(err, instances.ErrNotFound), errors.Is(err, instances.ErrInvalidState), errors.Is(err, instances.ErrExportLimit):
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
	case errors.Is(err, context.DeadlineExceeded):
		return (oapi.ExportInstance504JSONResponse{Code: "timeout", Message: "standby export made no progress before streaming"}).VisitExportInstanceResponse(w)
	case errors.Is(err, context.Canceled), errors.Is(err, instances.ErrInvalidState):
		return (oapi.ExportInstance409JSONResponse{Code: "conflict", Message: err.Error()}).VisitExportInstanceResponse(w)
	case errors.Is(err, instances.ErrExportLimit):
		return (oapi.ExportInstance503JSONResponse{Code: "export_limit", Message: err.Error()}).VisitExportInstanceResponse(w)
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
