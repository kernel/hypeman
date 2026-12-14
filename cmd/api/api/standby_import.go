package api

import (
	"context"
	"errors"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"golang.org/x/sys/unix"
)

func (s *ApiService) ImportInstance(ctx context.Context, req oapi.ImportInstanceRequestObject) (oapi.ImportInstanceResponseObject, error) {
	if req.Body == nil || req.Body.SourceBearerToken == nil {
		return oapi.ImportInstance400JSONResponse{Code: "invalid_request", Message: "request body and source bearer token are required"}, nil
	}
	importer, ok := s.InstanceManager.(instances.StandbyImporter)
	if !ok {
		return oapi.ImportInstance500JSONResponse{Code: "internal_error", Message: "standby import unavailable"}, nil
	}
	result, err := importer.ImportStandby(ctx, instances.StandbyImportRequest{
		ID: req.Body.Id, ImportID: req.Body.ImportId, SourceURL: req.Body.SourceUrl,
		SourceBearerToken: *req.Body.SourceBearerToken, AllocateNetwork: req.Body.AllocateNetwork,
	})
	if err != nil {
		switch {
		// DeadlineExceeded is the server's own import timeout, so it is reported as a failure, not a client cancel.
		case errors.Is(err, context.Canceled), errors.Is(err, instances.ErrImportSourceCanceled):
			return oapi.ImportInstance499JSONResponse{Code: "transfer_canceled", Message: "standby transfer canceled or interrupted"}, nil
		case errors.Is(err, instances.ErrAlreadyExists):
			return oapi.ImportInstance409JSONResponse{Code: "conflict", Message: err.Error()}, nil
		case errors.Is(err, instances.ErrInvalidRequest):
			return oapi.ImportInstance400JSONResponse{Code: "invalid_request", Message: err.Error()}, nil
		case errors.Is(err, instances.ErrNotSupported), errors.Is(err, standbyarchive.ErrInvalidArchive):
			return oapi.ImportInstance422JSONResponse{Code: "incompatible_snapshot", Message: err.Error()}, nil
		case errors.Is(err, instances.ErrImportDependency), errors.Is(err, instances.ErrImportSource):
			return oapi.ImportInstance424JSONResponse{Code: "dependency_failed", Message: err.Error()}, nil
		case errors.Is(err, instances.ErrImportDisk), errors.Is(err, unix.ENOSPC):
			return oapi.ImportInstance507JSONResponse{Code: "insufficient_storage", Message: "insufficient disk for standby import"}, nil
		default:
			logger.FromContext(ctx).ErrorContext(ctx, "standby import failed", "instance_id", req.Body.Id, "error", err)
			return oapi.ImportInstance500JSONResponse{Code: "internal_error", Message: "standby import failed"}, nil
		}
	}
	inst := result.Instance
	body := oapi.StandbyImportResult{
		Id: inst.Id, Name: inst.Name, State: oapi.StandbyImportResultState(inst.State), Ip: inst.IP, Mac: inst.MAC,
		PendingNetworkReconfigure: inst.PendingNetworkReconfigure, TransferBytes: result.TransferBytes, DurationMs: result.Duration.Milliseconds(),
	}
	if result.Created {
		return oapi.ImportInstance201JSONResponse(body), nil
	}
	return oapi.ImportInstance200JSONResponse(body), nil
}
