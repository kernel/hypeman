package api

import (
	"context"
	"errors"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/snapshottransfer"
)

func (s *ApiService) StartStandbyMove(ctx context.Context, req oapi.StartStandbyMoveRequestObject) (oapi.StartStandbyMoveResponseObject, error) {
	if req.Body == nil {
		return oapi.StartStandbyMove400JSONResponse{Code: "invalid_request", Message: "request body is required"}, nil
	}
	job, err := s.SnapshotTransfer.StartStandbyMove(ctx, req.Id, snapshottransfer.StartTransferRequest{
		DestinationURL: req.Body.DestinationUrl,
	}, req.Params.XHypemanDestinationToken)
	switch {
	case err == nil:
		return oapi.StartStandbyMove202JSONResponse(toOAPISnapshotTransfer(*job)), nil
	case errors.Is(err, snapshottransfer.ErrInvalidRequest), errors.Is(err, instances.ErrInvalidRequest):
		return oapi.StartStandbyMove400JSONResponse{Code: "invalid_request", Message: err.Error()}, nil
	case errors.Is(err, instances.ErrNotFound):
		return oapi.StartStandbyMove404JSONResponse{Code: "not_found", Message: "instance not found"}, nil
	case errors.Is(err, snapshottransfer.ErrConflict), errors.Is(err, instances.ErrInvalidState), errors.Is(err, instances.ErrNotSupported):
		return oapi.StartStandbyMove409JSONResponse{Code: "conflict", Message: err.Error()}, nil
	default:
		logger.FromContext(ctx).ErrorContext(ctx, "start standby move failed", "instance_id", req.Id, "error", err)
		return oapi.StartStandbyMove500JSONResponse{Code: "internal_error", Message: "failed to start standby move"}, nil
	}
}

func (s *ApiService) GetStandbyMove(ctx context.Context, req oapi.GetStandbyMoveRequestObject) (oapi.GetStandbyMoveResponseObject, error) {
	job, err := s.SnapshotTransfer.GetStandbyMove(ctx, req.Id, req.MoveId)
	switch {
	case err == nil:
		return oapi.GetStandbyMove200JSONResponse(toOAPISnapshotTransfer(*job)), nil
	case errors.Is(err, snapshottransfer.ErrTransferNotFound):
		return oapi.GetStandbyMove404JSONResponse{Code: "not_found", Message: "standby move not found"}, nil
	default:
		logger.FromContext(ctx).ErrorContext(ctx, "get standby move failed", "move_id", req.MoveId, "error", err)
		return oapi.GetStandbyMove500JSONResponse{Code: "internal_error", Message: "failed to get standby move"}, nil
	}
}

func (s *ApiService) RestoreImportedStandby(ctx context.Context, req oapi.RestoreImportedStandbyRequestObject) (oapi.RestoreImportedStandbyResponseObject, error) {
	inst, err := s.SnapshotTransfer.RestoreImportedStandby(ctx, req.SessionId)
	switch {
	case err == nil:
		return oapi.RestoreImportedStandby200JSONResponse(instanceToOAPI(*inst)), nil
	case errors.Is(err, snapshottransfer.ErrSessionNotFound), errors.Is(err, instances.ErrSnapshotNotFound):
		return oapi.RestoreImportedStandby404JSONResponse{Code: "not_found", Message: "import session or snapshot not found"}, nil
	case errors.Is(err, snapshottransfer.ErrConflict), errors.Is(err, instances.ErrInvalidRequest), errors.Is(err, instances.ErrInvalidState), errors.Is(err, instances.ErrNotSupported), errors.Is(err, instances.ErrAlreadyExists):
		return oapi.RestoreImportedStandby409JSONResponse{Code: "conflict", Message: err.Error()}, nil
	default:
		logger.FromContext(ctx).ErrorContext(ctx, "restore imported standby failed", "session_id", req.SessionId, "error", err)
		return oapi.RestoreImportedStandby500JSONResponse{Code: "internal_error", Message: "failed to restore imported standby"}, nil
	}
}
