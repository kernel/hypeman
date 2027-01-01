package builds

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/tags"
)

// buildMetadata is the internal representation stored on disk
type buildMetadata struct {
	ID              string              `json:"id"`
	Status          string              `json:"status"`
	Tags            tags.Tags           `json:"tags,omitempty"`
	Request         *CreateBuildRequest `json:"request,omitempty"`
	ImageDigest     *string             `json:"image_digest,omitempty"`
	ImageRef        *string             `json:"image_ref,omitempty"`
	Error           *string             `json:"error,omitempty"`
	Provenance      *BuildProvenance    `json:"provenance,omitempty"`
	CreatedAt       time.Time           `json:"created_at"`
	StartedAt       *time.Time          `json:"started_at,omitempty"`
	CompletedAt     *time.Time          `json:"completed_at,omitempty"`
	DurationMS      *int64              `json:"duration_ms,omitempty"`
	BuilderInstance *string             `json:"builder_instance,omitempty"` // Instance ID of builder VM
}

// toBuild converts internal metadata to the public Build type
func (m *buildMetadata) toBuild() *Build {
	var builderID *string
	if m.Request != nil && m.Request.BuilderID != "" {
		id := m.Request.BuilderID
		builderID = &id
	}
	return &Build{
		ID:                m.ID,
		Status:            m.Status,
		Tags:              tags.Clone(m.Tags),
		ImageDigest:       m.ImageDigest,
		ImageRef:          m.ImageRef,
		Error:             m.Error,
		Provenance:        m.Provenance,
		CreatedAt:         m.CreatedAt,
		StartedAt:         m.StartedAt,
		CompletedAt:       m.CompletedAt,
		DurationMS:        m.DurationMS,
		BuilderInstanceID: m.BuilderInstance,
		BuilderID:         builderID,
	}
}

// writeMetadata writes build metadata to disk atomically
func writeMetadata(p *paths.Paths, meta *buildMetadata) error {
	if err := paths.ValidatePathComponent(meta.ID); err != nil {
		return err
	}
	dir := p.BuildDir(meta.ID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create build directory: %w", err)
	}

	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal metadata: %w", err)
	}

	// Write atomically via temp file
	tempPath := p.BuildMetadata(meta.ID) + ".tmp"
	if err := os.WriteFile(tempPath, data, 0644); err != nil {
		return fmt.Errorf("write temp metadata: %w", err)
	}

	finalPath := p.BuildMetadata(meta.ID)
	if err := os.Rename(tempPath, finalPath); err != nil {
		os.Remove(tempPath)
		return fmt.Errorf("rename metadata: %w", err)
	}

	return nil
}

// readMetadata reads build metadata from disk
func readMetadata(p *paths.Paths, id string) (*buildMetadata, error) {
	if err := paths.ValidatePathComponent(id); err != nil {
		return nil, ErrNotFound
	}
	path := p.BuildMetadata(id)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("read metadata: %w", err)
	}

	var meta buildMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("unmarshal metadata: %w", err)
	}

	return &meta, nil
}

// listAllBuilds returns all builds sorted by creation time (newest first)
func listAllBuilds(p *paths.Paths) ([]*buildMetadata, error) {
	buildsDir := p.BuildsDir()

	entries, err := os.ReadDir(buildsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read builds directory: %w", err)
	}

	var metas []*buildMetadata
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		meta, err := readMetadata(p, entry.Name())
		if err != nil {
			continue // Skip invalid entries
		}
		metas = append(metas, meta)
	}

	// Sort by created_at descending (newest first)
	sort.Slice(metas, func(i, j int) bool {
		return metas[i].CreatedAt.After(metas[j].CreatedAt)
	})

	return metas, nil
}

// listPendingBuilds returns builds that need to be recovered on startup
// Returns builds with status queued/building, sorted by created_at (oldest first for FIFO)
func listPendingBuilds(p *paths.Paths) ([]*buildMetadata, error) {
	all, err := listAllBuilds(p)
	if err != nil {
		return nil, err
	}

	var pending []*buildMetadata
	for _, meta := range all {
		switch meta.Status {
		case StatusQueued, StatusBuilding, StatusPushing:
			pending = append(pending, meta)
		}
	}

	// Sort by created_at ascending (oldest first for FIFO recovery)
	sort.Slice(pending, func(i, j int) bool {
		return pending[i].CreatedAt.Before(pending[j].CreatedAt)
	})

	return pending, nil
}

// deleteBuild removes a build's data from disk
func deleteBuild(p *paths.Paths, id string) error {
	if err := paths.ValidatePathComponent(id); err != nil {
		return ErrNotFound
	}
	dir := p.BuildDir(id)

	// Check if exists
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return fmt.Errorf("stat build directory: %w", err)
	}

	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove build directory: %w", err)
	}

	return nil
}

// ensureLogsDir ensures the logs directory exists for a build
func ensureLogsDir(p *paths.Paths, id string) error {
	if err := paths.ValidatePathComponent(id); err != nil {
		return err
	}
	logsDir := p.BuildLogs(id)
	return os.MkdirAll(logsDir, 0755)
}

// appendLog appends log data to the build log file
func appendLog(p *paths.Paths, id string, data []byte) error {
	if err := ensureLogsDir(p, id); err != nil {
		return err
	}

	logPath := p.BuildLog(id)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	defer f.Close()

	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write log: %w", err)
	}

	return nil
}

// writeLog writes the complete build log file, replacing any existing content.
// This is used to persist the authoritative complete logs from result.Logs,
// which may contain lines that were dropped during streaming due to channel overflow.
func writeLog(p *paths.Paths, id string, data []byte) error {
	if err := ensureLogsDir(p, id); err != nil {
		return err
	}

	// Usually nothing was dropped and the file is already complete. Leave it alone
	// then: truncating it makes the tail -f in StreamBuildEvents print it all again.
	logPath := p.BuildLog(id)
	if current, err := os.ReadFile(logPath); err == nil && bytes.Equal(current, data) {
		return nil
	}
	return os.WriteFile(logPath, data, 0644)
}

// readLog reads the build log file
func readLog(p *paths.Paths, id string) ([]byte, error) {
	if err := paths.ValidatePathComponent(id); err != nil {
		return nil, ErrNotFound
	}
	logPath := p.BuildLog(id)
	data, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // No logs yet
		}
		return nil, fmt.Errorf("read log: %w", err)
	}
	return data, nil
}

// writeBuildConfig writes the build config for the builder VM
func writeBuildConfig(p *paths.Paths, id string, config *BuildConfig) error {
	if err := paths.ValidatePathComponent(id); err != nil {
		return err
	}
	dir := p.BuildDir(id)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create build directory: %w", err)
	}

	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal build config: %w", err)
	}

	configPath := p.BuildConfig(id)
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		return fmt.Errorf("write build config: %w", err)
	}

	return nil
}

// readBuildConfig reads the build config for a build
func readBuildConfig(p *paths.Paths, id string) (*BuildConfig, error) {
	if err := paths.ValidatePathComponent(id); err != nil {
		return nil, ErrNotFound
	}
	configPath := p.BuildConfig(id)
	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("read build config: %w", err)
	}

	var config BuildConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("unmarshal build config: %w", err)
	}

	return &config, nil
}
