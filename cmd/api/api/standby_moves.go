package api

import (
	"context"
	"errors"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/snapshottransfer"
)

func (s *ApiService) ExportStandbyCopy(ctx context.Context, req oapi.ExportStandbyCopyRequestObject) (oapi.ExportStandbyCopyResponseObject, error) {
	copy, err := s.InstanceManager.ExportStandbyCopy(ctx, req.Id)
	switch {
	case err == nil:
		return oapi.ExportStandbyCopy201JSONResponse(toOAPIStandbyCopy(*copy)), nil
	case errors.Is(err, instances.ErrNotFound):
		return oapi.ExportStandbyCopy404JSONResponse{Code: "not_found", Message: "instance not found"}, nil
	case errors.Is(err, instances.ErrInvalidState), errors.Is(err, instances.ErrNotSupported):
		return oapi.ExportStandbyCopy409JSONResponse{Code: "conflict", Message: err.Error()}, nil
	default:
		logger.FromContext(ctx).ErrorContext(ctx, "export standby copy failed", "instance_id", req.Id, "error", err)
		return oapi.ExportStandbyCopy500JSONResponse{Code: "internal_error", Message: "failed to export standby copy"}, nil
	}
}

func (s *ApiService) DeleteStandbyCopy(ctx context.Context, req oapi.DeleteStandbyCopyRequestObject) (oapi.DeleteStandbyCopyResponseObject, error) {
	err := s.InstanceManager.DeleteStandbyCopy(ctx, req.Id, instances.StandbyCopy{
		InstanceID: req.Id,
		Generation: req.Params.Generation,
		Host:       req.Params.Host,
		IP:         req.Params.Ip,
	})
	switch {
	case err == nil:
		return oapi.DeleteStandbyCopy204Response{}, nil
	case errors.Is(err, instances.ErrInvalidRequest):
		return oapi.DeleteStandbyCopy400JSONResponse{Code: "invalid_request", Message: err.Error()}, nil
	case errors.Is(err, instances.ErrInvalidState), errors.Is(err, instances.ErrSnapshotNotFound):
		return oapi.DeleteStandbyCopy409JSONResponse{Code: "conflict", Message: err.Error()}, nil
	default:
		logger.FromContext(ctx).ErrorContext(ctx, "delete standby copy failed", "instance_id", req.Id, "error", err)
		return oapi.DeleteStandbyCopy500JSONResponse{Code: "internal_error", Message: "failed to delete standby copy"}, nil
	}
}

func (s *ApiService) PrepareImportedStandby(ctx context.Context, req oapi.PrepareImportedStandbyRequestObject) (oapi.PrepareImportedStandbyResponseObject, error) {
	session, err := s.SnapshotTransfer.PrepareImportedStandby(ctx, req.SessionId)
	switch {
	case err == nil:
		return oapi.PrepareImportedStandby202JSONResponse(toOAPISnapshotImportSession(*session)), nil
	case errors.Is(err, snapshottransfer.ErrSessionNotFound):
		return oapi.PrepareImportedStandby404JSONResponse{Code: "not_found", Message: "import session not found"}, nil
	case errors.Is(err, snapshottransfer.ErrConflict):
		return oapi.PrepareImportedStandby409JSONResponse{Code: "conflict", Message: err.Error()}, nil
	default:
		logger.FromContext(ctx).ErrorContext(ctx, "queue paused import failed", "session_id", req.SessionId, "error", err)
		return oapi.PrepareImportedStandby500JSONResponse{Code: "internal_error", Message: "failed to queue paused import"}, nil
	}
}

func toOAPIStandbyCopy(copy instances.StandbyCopy) oapi.StandbyCopy {
	return oapi.StandbyCopy{InstanceId: copy.InstanceID, Generation: copy.Generation, Host: copy.Host, Ip: copy.IP}
}
