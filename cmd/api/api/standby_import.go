package api

import (
	"context"
	"errors"
	"time"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/oapi"
)

// maxImportWait keeps a long poll under the API's 60-second request timeout.
const maxImportWait = 50 * time.Second

func (s *ApiService) ImportInstance(ctx context.Context, req oapi.ImportInstanceRequestObject) (oapi.ImportInstanceResponseObject, error) {
	if req.Body == nil || req.Body.SourceBearerToken == nil {
		return oapi.ImportInstance400JSONResponse{Code: "invalid_request", Message: "request body and source bearer token are required"}, nil
	}
	importer, ok := s.InstanceManager.(instances.StandbyImporter)
	if !ok {
		return oapi.ImportInstance500JSONResponse{Code: "internal_error", Message: "standby import unavailable"}, nil
	}
	status, started, err := importer.StartStandbyImport(ctx, instances.StandbyImportRequest{
		ID: req.Body.Id, ImportID: req.Body.ImportId, SourceURL: req.Body.SourceUrl,
		SourceBearerToken: *req.Body.SourceBearerToken,
	})
	switch {
	case errors.Is(err, instances.ErrInvalidRequest):
		return oapi.ImportInstance400JSONResponse{Code: "invalid_request", Message: err.Error()}, nil
	case errors.Is(err, instances.ErrAlreadyExists):
		return oapi.ImportInstance409JSONResponse{Code: "conflict", Message: err.Error()}, nil
	case err != nil:
		logger.FromContext(ctx).ErrorContext(ctx, "failed to start standby import", "instance_id", req.Body.Id, "error", err)
		return oapi.ImportInstance500JSONResponse{Code: "internal_error", Message: "failed to start standby import"}, nil
	}
	if started {
		return oapi.ImportInstance202JSONResponse(s.standbyImportToOAPI(ctx, status)), nil
	}
	return oapi.ImportInstance200JSONResponse(s.standbyImportToOAPI(ctx, status)), nil
}

func (s *ApiService) GetInstanceImport(ctx context.Context, req oapi.GetInstanceImportRequestObject) (oapi.GetInstanceImportResponseObject, error) {
	importer, ok := s.InstanceManager.(instances.StandbyImporter)
	if !ok {
		return oapi.GetInstanceImport404JSONResponse{Code: "not_found", Message: "no standby import for this instance"}, nil
	}
	var wait time.Duration
	if req.Params.Wait != nil && *req.Params.Wait != "" {
		parsed, err := time.ParseDuration(*req.Params.Wait)
		if err != nil || parsed < 0 {
			return oapi.GetInstanceImport400JSONResponse{Code: "invalid_wait", Message: "wait must be a non-negative duration such as 30s"}, nil
		}
		wait = min(parsed, maxImportWait)
	}
	status, err := importer.GetStandbyImport(ctx, req.Id, wait)
	switch {
	case errors.Is(err, instances.ErrNotFound):
		return oapi.GetInstanceImport404JSONResponse{Code: "not_found", Message: "no standby import for this instance"}, nil
	case err != nil:
		logger.FromContext(ctx).ErrorContext(ctx, "failed to read standby import", "instance_id", req.Id, "error", err)
		return oapi.GetInstanceImport500JSONResponse{Code: "internal_error", Message: "failed to read standby import"}, nil
	}
	return oapi.GetInstanceImport200JSONResponse(s.standbyImportToOAPI(ctx, status)), nil
}

func (s *ApiService) CancelInstanceImport(ctx context.Context, req oapi.CancelInstanceImportRequestObject) (oapi.CancelInstanceImportResponseObject, error) {
	importer, ok := s.InstanceManager.(instances.StandbyImporter)
	if !ok {
		return oapi.CancelInstanceImport404JSONResponse{Code: "not_found", Message: "no standby import for this instance"}, nil
	}
	status, err := importer.CancelStandbyImport(ctx, req.Id)
	switch {
	case errors.Is(err, instances.ErrNotFound):
		return oapi.CancelInstanceImport404JSONResponse{Code: "not_found", Message: "no standby import for this instance"}, nil
	case err != nil:
		logger.FromContext(ctx).ErrorContext(ctx, "failed to cancel standby import", "instance_id", req.Id, "error", err)
		return oapi.CancelInstanceImport500JSONResponse{Code: "internal_error", Message: "failed to cancel standby import"}, nil
	}
	return oapi.CancelInstanceImport200JSONResponse(s.standbyImportToOAPI(ctx, status)), nil
}

func (s *ApiService) standbyImportToOAPI(ctx context.Context, status *instances.StandbyImportStatus) oapi.StandbyImport {
	out := oapi.StandbyImport{
		Id: status.ID, ImportId: status.ImportID, State: oapi.StandbyImportState(status.State),
		TransferBytes: status.TransferBytes, FinishedAt: status.FinishedAt,
	}
	if !status.StartedAt.IsZero() {
		out.StartedAt = &status.StartedAt
	}
	if e := status.Error; e != nil {
		out.Error = &oapi.StandbyImportError{Code: e.Code, Message: e.Message, Retryable: e.Retryable}
	}
	if status.State == instances.StandbyImportSucceeded {
		if inst, err := s.InstanceManager.GetInstance(ctx, status.ID); err == nil {
			oapiInst := instanceToOAPI(*inst)
			out.Instance = &oapiInst
		}
	}
	return out
}
