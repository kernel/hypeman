package builds

import (
	"context"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/kernel/hypeman/lib/images"
)

type mirrorImageFunc func(context.Context, string, images.MirrorRequest, *authn.AuthConfig) (*images.MirrorResult, error)

// mirrorBaseImagesForBuild extracts base image references from the build's
// Dockerfile and mirrors each one to the local registry. BuildKit is configured
// with our registry as a mirror for docker.io, so pre-cached images will be
// served locally without pulling from Docker Hub.
//
// Individual mirror failures are logged but do not fail the build (graceful
// degradation — BuildKit will pull from Docker Hub as before).
func (m *manager) mirrorBaseImagesForBuild(ctx context.Context, id string, req CreateBuildRequest) error {
	// Get Dockerfile content: prefer inline Dockerfile, fall back to tarball
	var dockerfileContent string
	if req.Dockerfile != "" {
		dockerfileContent = req.Dockerfile
	} else {
		tarballPath := m.paths.BuildSourceDir(id) + "/source.tar.gz"
		content, err := ExtractDockerfileFromTarball(tarballPath)
		if err != nil {
			m.logger.Warn("could not extract Dockerfile from tarball for mirroring",
				"id", id, "error", err)
			return nil
		}
		dockerfileContent = content
	}

	// Parse FROM references
	refs := ParseDockerfileFROMs(dockerfileContent)
	if len(refs) == 0 {
		return nil
	}

	m.logger.Info("mirroring base images to local registry", "id", id, "images", refs)

	// Registry permissions use repository names without tags or digests.
	seen := make(map[string]bool)
	var repoPerms []RepoPermission
	for _, ref := range refs {
		repo := ref
		if idx := strings.LastIndex(repo, "@"); idx != -1 {
			repo = repo[:idx]
		}
		if idx := strings.LastIndex(repo, ":"); idx > 0 {
			repo = repo[:idx]
		}
		if !seen[repo] {
			seen[repo] = true
			repoPerms = append(repoPerms, RepoPermission{Repo: repo, Scope: "push"})
		}
	}
	registryToken, err := m.issueGrant(id, repoPerms, 10*time.Minute)
	if err != nil {
		return err
	}
	defer m.config.RegistryGrants.RevokeBuild(id)
	// go-containerregistry sends Basic auth only if both fields are nonempty.
	authConfig := &authn.AuthConfig{Username: registryToken, Password: "x"}

	for _, ref := range refs {
		result, err := m.mirrorImage(ctx, m.config.RegistryURL, images.MirrorRequest{
			SourceImage: ref,
		}, authConfig)
		if err != nil {
			m.logger.Warn("failed to mirror base image",
				"id", id, "image", ref, "error", err)
			continue
		}
		m.logger.Info("mirrored base image",
			"id", id, "image", ref, "local_ref", result.LocalRef, "digest", result.Digest)
	}

	return nil
}
