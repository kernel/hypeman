package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"golang.org/x/sys/unix"
)

type StandbyImportState string

const (
	StandbyImportRunning   StandbyImportState = "running"
	StandbyImportSucceeded StandbyImportState = "succeeded"
	StandbyImportFailed    StandbyImportState = "failed"
)

// StandbyImportError describes a failed import. Retryable means the same request
// with a new import_id may succeed without any change on the caller's side.
type StandbyImportError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// StandbyImportStatus is the latest import of an instance ID. It is kept in
// <data_dir>/imports/<id>.json, so a failure or restart is still reported after
// the job ends. The record is removed when the instance is deleted, or
// importRecordTTL after the import finished. A succeeded import whose record is
// gone is still reported from the instance's import ID, without times or bytes,
// until the instance wakes.
type StandbyImportStatus struct {
	ID            string              `json:"id"`
	ImportID      string              `json:"import_id"`
	State         StandbyImportState  `json:"state"`
	TransferBytes int64               `json:"transfer_bytes"`
	StartedAt     time.Time           `json:"started_at,omitzero"`
	FinishedAt    *time.Time          `json:"finished_at,omitempty"`
	Error         *StandbyImportError `json:"error,omitempty"`
}

type StandbyImporter interface {
	// StartStandbyImport starts an import in the background. A request repeating
	// the import_id of the ID's latest import returns that import and started=false.
	StartStandbyImport(ctx context.Context, req StandbyImportRequest) (status *StandbyImportStatus, started bool, err error)
	// GetStandbyImport returns the ID's latest import, first waiting up to wait for
	// a running import to finish. It returns ErrNotFound when there is none.
	GetStandbyImport(ctx context.Context, id string, wait time.Duration) (*StandbyImportStatus, error)
	// CancelStandbyImport cancels a running import and returns its final status.
	CancelStandbyImport(ctx context.Context, id string) (*StandbyImportStatus, error)
	// ShutdownStandbyImports cancels running imports and waits for them to record
	// their status. Imports cannot be started afterwards.
	ShutdownStandbyImports(ctx context.Context) error
}

var (
	errImportCanceled = errors.New("standby import canceled")
	errImportShutdown = errors.New("standby import interrupted by a hypeman restart")
)

type standbyImports struct {
	mu     sync.Mutex
	jobs   map[string]*standbyImportJob
	closed bool
	wg     sync.WaitGroup
}

type standbyImportJob struct {
	status StandbyImportStatus // guarded by standbyImports.mu
	bytes  atomic.Int64
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// snapshot is called with standbyImports.mu held.
func (j *standbyImportJob) snapshot() *StandbyImportStatus {
	s := j.status
	s.TransferBytes = j.bytes.Load()
	return &s
}

func importsDir(p *paths.Paths) string { return filepath.Join(p.DataDir(), "imports") }

func importRecordPath(p *paths.Paths, id string) string {
	return filepath.Join(importsDir(p), id+".json")
}

func (m *manager) StartStandbyImport(ctx context.Context, req StandbyImportRequest) (*StandbyImportStatus, bool, error) {
	if err := m.validateStandbyImportRequest(req); err != nil {
		return nil, false, err
	}
	m.imports.mu.Lock()
	defer m.imports.mu.Unlock()
	if m.imports.closed {
		return nil, false, errors.New("hypeman is shutting down")
	}
	if job := m.imports.jobs[req.ID]; job != nil {
		if job.status.ImportID == req.ImportID {
			return job.snapshot(), false, nil
		}
		return nil, false, fmt.Errorf("%w: another import of this instance is running", ErrAlreadyExists)
	}
	prev, err := m.recordedImport(req.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	if prev != nil && prev.ImportID == req.ImportID {
		return prev, false, nil
	}
	if _, err := os.Lstat(m.paths.InstanceDir(req.ID)); err == nil {
		return nil, false, fmt.Errorf("%w: instance already exists", ErrAlreadyExists)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}

	job := &standbyImportJob{
		status: StandbyImportStatus{ID: req.ID, ImportID: req.ImportID, State: StandbyImportRunning, StartedAt: time.Now().UTC()},
		done:   make(chan struct{}),
	}
	// Writing the record first lets a restart report the import as interrupted.
	if err := writeImportRecord(m.paths, &job.status); err != nil {
		return nil, false, err
	}
	// The job outlives the request but keeps its logger and trace values.
	jobCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	job.cancel = cancel
	m.imports.jobs[req.ID] = job
	m.imports.wg.Add(1)
	go m.runStandbyImport(jobCtx, job, req)
	return job.snapshot(), true, nil
}

func (m *manager) runStandbyImport(ctx context.Context, job *standbyImportJob, req StandbyImportRequest) {
	defer m.imports.wg.Done()
	err := func() (err error) {
		// The job runs outside the HTTP recover middleware; a panic fails this
		// import instead of the daemon.
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("standby import panicked: %v", r)
			}
		}()
		return m.importStandby(ctx, req, &job.bytes)
	}()
	if cause := context.Cause(ctx); err != nil && (errors.Is(cause, errImportCanceled) || errors.Is(cause, errImportShutdown)) {
		err = cause
	}
	job.cancel(nil)
	finished := time.Now().UTC()

	m.imports.mu.Lock()
	defer m.imports.mu.Unlock()
	status := job.snapshot()
	status.FinishedAt = &finished
	status.State = StandbyImportSucceeded
	if err != nil {
		status.State = StandbyImportFailed
		status.Error = standbyImportFailure(err)
		if status.Error.Code == "internal_error" {
			logger.FromContext(ctx).ErrorContext(ctx, "standby import failed", "instance_id", req.ID, "import_id", req.ImportID, "error", err)
		}
	}
	if err := writeImportRecord(m.paths, status); err != nil {
		logger.FromContext(ctx).ErrorContext(ctx, "failed to record standby import status", "instance_id", req.ID, "error", err)
	}
	job.status = *status
	delete(m.imports.jobs, req.ID)
	close(job.done)
}

func (m *manager) GetStandbyImport(ctx context.Context, id string, wait time.Duration) (*StandbyImportStatus, error) {
	if validateInstanceName(id) != nil {
		return nil, ErrNotFound
	}
	m.imports.mu.Lock()
	job := m.imports.jobs[id]
	m.imports.mu.Unlock()
	if job != nil && wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-job.done:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	m.imports.mu.Lock()
	defer m.imports.mu.Unlock()
	if job := m.imports.jobs[id]; job != nil {
		return job.snapshot(), nil
	}
	status, err := m.recordedImport(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return status, err
}

// recordedImport reads the ID's stored status. It is called with imports.mu held
// and no live job for the ID, so a running record means the job's final status
// write failed; it is reported as interrupted.
func (m *manager) recordedImport(id string) (*StandbyImportStatus, error) {
	status, err := readImportRecord(importRecordPath(m.paths, id))
	if errors.Is(err, os.ErrNotExist) {
		if importID := publishedImportID(m.paths, id); importID != "" {
			return &StandbyImportStatus{ID: id, ImportID: importID, State: StandbyImportSucceeded}, nil
		}
	}
	if err == nil && status.State == StandbyImportRunning {
		status.State = StandbyImportFailed
		status.Error = standbyImportFailure(errImportShutdown)
	}
	return status, err
}

func (m *manager) CancelStandbyImport(ctx context.Context, id string) (*StandbyImportStatus, error) {
	if validateInstanceName(id) != nil {
		return nil, ErrNotFound
	}
	m.imports.mu.Lock()
	job := m.imports.jobs[id]
	m.imports.mu.Unlock()
	if job != nil {
		job.cancel(errImportCanceled)
		select {
		case <-job.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return m.GetStandbyImport(ctx, id, 0)
}

func (m *manager) ShutdownStandbyImports(ctx context.Context) error {
	m.imports.mu.Lock()
	m.imports.closed = true
	for _, job := range m.imports.jobs {
		job.cancel(errImportShutdown)
	}
	m.imports.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.imports.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// importRecordTTL is how long a finished import's status record is kept.
const importRecordTTL = 24 * time.Hour

// StartStandbyImportGC removes finished import records older than importRecordTTL,
// once now and then hourly until ctx ends.
func (m *manager) StartStandbyImportGC(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			m.gcStandbyImportRecords(time.Now())
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// gcStandbyImportRecords removes records last written before now-importRecordTTL
// whose import is not running. Stages are left to startup recovery.
func (m *manager) gcStandbyImportRecords(now time.Time) {
	m.imports.mu.Lock()
	defer m.imports.mu.Unlock()
	log := logger.FromContext(context.Background())
	entries, err := os.ReadDir(importsDir(m.paths))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn("failed to list standby import records", "error", err)
		}
		return
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() || m.imports.jobs[id] != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < importRecordTTL {
			continue
		}
		if err := os.Remove(filepath.Join(importsDir(m.paths), entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn("failed to remove standby import record", "instance_id", id, "error", err)
		}
	}
}

// removeStandbyImportRecord drops the status of a deleted instance's import.
func (m *manager) removeStandbyImportRecord(id string) {
	if err := os.Remove(importRecordPath(m.paths, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.FromContext(context.Background()).WarnContext(context.Background(), "failed to remove standby import status", "instance_id", id, "error", err)
	}
}

// standbyImportFailure maps an import error to the code and retryability reported
// in the import's status.
func standbyImportFailure(err error) *StandbyImportError {
	fail := func(code string, retryable bool, message string) *StandbyImportError {
		return &StandbyImportError{Code: code, Message: message, Retryable: retryable}
	}
	switch {
	case errors.Is(err, errImportCanceled):
		return fail("canceled", true, err.Error())
	case errors.Is(err, errImportShutdown):
		return fail("interrupted", true, err.Error())
	case errors.Is(err, errTransferStalled):
		return fail("transfer_stalled", true, err.Error())
	case errors.Is(err, ErrImportSourceCanceled):
		return fail("source_interrupted", true, err.Error())
	case errors.Is(err, ErrImportSource):
		return fail("source_unavailable", true, err.Error())
	case errors.Is(err, ErrImageNotReady):
		return fail("image_pulling", true, err.Error())
	case errors.Is(err, ErrImportDisk), errors.Is(err, unix.ENOSPC):
		return fail("insufficient_storage", true, "insufficient disk for standby import")
	case errors.Is(err, ErrAlreadyExists):
		return fail("conflict", false, err.Error())
	case errors.Is(err, ErrInvalidRequest):
		return fail("invalid_request", false, err.Error())
	case errors.Is(err, ErrImportDependency):
		return fail("dependency_failed", false, err.Error())
	case errors.Is(err, ErrNotSupported), errors.Is(err, standbyarchive.ErrInvalidArchive):
		return fail("incompatible_snapshot", false, err.Error())
	}
	return fail("internal_error", false, "standby import failed")
}

func readImportRecord(path string) (*StandbyImportStatus, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var status StandbyImportStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, fmt.Errorf("read standby import status %s: %w", path, err)
	}
	return &status, nil
}

func writeImportRecord(p *paths.Paths, status *StandbyImportStatus) error {
	path := importRecordPath(p, status.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RecoverStandbyImports runs at startup, before imports are accepted. It removes
// stages left by interrupted imports and records imports that were running as
// interrupted, or as succeeded when the instance was published before the
// restart. Errors are reported for the caller to log; they never block startup.
func RecoverStandbyImports(p *paths.Paths) error {
	dir := importsDir(p)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".tmp") {
			if err := os.RemoveAll(path); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		status, err := readImportRecord(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if status.State != StandbyImportRunning {
			continue
		}
		finished := time.Now().UTC()
		status.FinishedAt = &finished
		if importPublished(p, status) {
			status.State = StandbyImportSucceeded
		} else {
			status.State = StandbyImportFailed
			status.Error = standbyImportFailure(errImportShutdown)
		}
		if err := writeImportRecord(p, status); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// importPublished reports whether the import's instance was published, which
// happens just before its status is recorded as succeeded.
func importPublished(p *paths.Paths, status *StandbyImportStatus) bool {
	return publishedImportID(p, status.ID) == status.ImportID
}

// publishedImportID returns the import ID of instance id, which is set when an
// import publishes it and cleared when it first wakes.
func publishedImportID(p *paths.Paths, id string) string {
	data, err := os.ReadFile(filepath.Join(p.InstanceDir(id), standbyarchive.MetadataPath))
	if err != nil {
		return ""
	}
	var meta struct {
		ImportID string `json:"import_id"`
	}
	if json.Unmarshal(data, &meta) != nil {
		return ""
	}
	return meta.ImportID
}
