package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/logger"
	mw "github.com/kernel/hypeman/lib/middleware"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/standbyarchive"
)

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
	exporter, ok := r.manager.(instances.StandbyExporter)
	if !ok {
		return (oapi.ExportInstance500JSONResponse{Code: "internal_error", Message: "standby export unavailable"}).VisitExportInstanceResponse(w)
	}
	started := false
	err := exporter.ExportStandby(r.ctx, r.id, func(ctx context.Context, write instances.StandbyStream) error {
		controller := http.NewResponseController(w)
		var stop func() bool
		done := make(chan struct{})
		defer func() {
			if stop != nil && !stop() {
				<-done
			}
		}()
		err := write(w, func() error {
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
		if started {
			// Only a completed stream carries "complete". A failed stream sends
			// "failed". A canceled stream breaks the connection, so the body ends
			// without its terminating chunk.
			if err == nil {
				w.Header().Set(standbyarchive.StatusTrailer, "complete")
			} else {
				w.Header().Set(standbyarchive.StatusTrailer, "failed")
			}
		}
		return err
	})
	if err == nil {
		return nil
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
