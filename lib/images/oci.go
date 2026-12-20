package images

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	gcr "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kernel/hypeman/lib/ocicache"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/umoci/oci/cas/dir"
	"github.com/opencontainers/umoci/oci/casext"
	"github.com/opencontainers/umoci/oci/layer"
)

// ociClient handles OCI image operations without requiring Docker daemon
type ociClient struct {
	cacheDir string
	// reusableMachineLayers returns, for each layer of a macOS chain with diffIDs, a
	// ready image's disk to clone instead of unpacking it, or "".
	reusableMachineLayers func(diffIDs []string) []string
}

type credentialedManifestInspector struct {
	client      *ociClient
	credentials *authn.AuthConfig
}

func (i *credentialedManifestInspector) inspectManifestWithPlatform(ctx context.Context, imageRef string, platform gcr.Platform) (string, error) {
	return i.client.inspectManifestWithPlatformAuth(ctx, imageRef, platform, i.credentials)
}

func (i *credentialedManifestInspector) inspectDigestPlatform(ctx context.Context, imageRef string, requested gcr.Platform) (Platform, string, error) {
	return i.client.inspectDigestPlatformAuth(ctx, imageRef, requested, i.credentials)
}

// digestToLayoutTag converts a digest to a valid OCI layout tag.
// Uses just the hex portion without the algorithm prefix.
// Example: "sha256:abc123..." -> "abc123..."
func digestToLayoutTag(digest string) string {
	// Extract just the hex hash after the colon
	parts := strings.SplitN(digest, ":", 2)
	if len(parts) == 2 {
		return parts[1]
	}
	return digest // Fallback if no colon found
}

// existsInLayout checks if a digest already exists in the OCI layout cache.
func (c *ociClient) existsInLayout(layoutTag string) bool {
	casEngine, err := dir.Open(c.cacheDir)
	if err != nil {
		return false
	}
	defer casEngine.Close()

	engine := casext.NewEngine(casEngine)
	descriptorPaths, err := engine.ResolveReference(context.Background(), layoutTag)
	if err != nil {
		return false
	}

	return len(descriptorPaths) > 0
}

// newOCIClient creates a new OCI client
func newOCIClient(cacheDir string) (*ociClient, error) {
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}
	return &ociClient{cacheDir: cacheDir}, nil
}

// vmPlatform returns the target platform for VM images: a Linux guest on the
// host architecture. Hypeman VMs are always Linux regardless of host OS.
func vmPlatform() gcr.Platform {
	return hostPlatform().ToGCR()
}

// inspectManifest synchronously inspects a remote image to get its digest
// without pulling the image. This is used for upfront digest discovery.
// For multi-arch images, it returns the platform-specific manifest digest
// (matching the current host platform) rather than the manifest index digest.
func (c *ociClient) inspectManifest(ctx context.Context, imageRef string) (string, error) {
	return c.inspectManifestWithPlatform(ctx, imageRef, vmPlatform())
}

// inspectManifestWithPlatform synchronously inspects a remote image to get its digest
// for a specific platform.
func (c *ociClient) inspectManifestWithPlatform(ctx context.Context, imageRef string, platform gcr.Platform) (string, error) {
	return c.inspectManifestWithPlatformAuth(ctx, imageRef, platform, nil)
}

func (c *ociClient) inspectManifestWithPlatformAuth(ctx context.Context, imageRef string, platform gcr.Platform, credentials *authn.AuthConfig) (string, error) {
	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return "", fmt.Errorf("parse image reference: %w", err)
	}

	// Use remote.Image with platform filtering to get the platform-specific digest.
	// For multi-arch images, this resolves the manifest index to the correct platform.
	// This matches what pullToOCILayout does to ensure cache key consistency.
	// Note: remote.Image is lazy - it only fetches the manifest, not layer blobs.
	//
	// Registry-error classification (rate-limit, not-found, platform-not-available)
	// is centralized here so callers can `%w` the result without re-wrapping.
	opts := registryRemoteOptions(ctx, credentials)
	opts = append(opts, remote.WithPlatform(platform))
	img, err := remote.Image(ref, opts...)
	if err != nil {
		return "", fmt.Errorf("fetch manifest: %w", ClassifyRegistryError(err))
	}

	// remote.Image is lazy, so the "no child with platform" error for a multi-arch
	// index surfaces here rather than from remote.Image above; classify it too.
	digest, err := img.Digest()
	if err != nil {
		return "", fmt.Errorf("get image digest: %w", ClassifyRegistryError(err))
	}

	return digest.String(), nil
}

// inspectDigestPlatform resolves a digest-pinned reference to a concrete image
// for the requested platform and returns both the platform that image's config
// declares and the resolved child digest. It is used to validate a user-supplied
// --platform against a digest ref and to record the resolved (child) digest.
//
// The pinned digest can name either a single-arch image manifest or a multi-arch
// index (manifest list). These need opposite handling, which is why we fetch the
// descriptor first and branch on its media type:
//   - For an image manifest, the digest IS the architecture; WithPlatform must
//     NOT be passed, since go-containerregistry would re-resolve the parent index
//     to a host-matching child and the requested platform would never be checked.
//   - For an index, WithPlatform IS correct: it selects the child for the
//     requested platform (a missing child surfaces as "no child with platform"
//     -> ErrPlatformNotAvailable -> 404 via ClassifyRegistryError).
//
// A digest absent from the registry surfaces as a not-found error, classified by
// ClassifyRegistryError.
func (c *ociClient) inspectDigestPlatform(ctx context.Context, imageRef string, requested gcr.Platform) (Platform, string, error) {
	return c.inspectDigestPlatformAuth(ctx, imageRef, requested, nil)
}

func (c *ociClient) inspectDigestPlatformAuth(ctx context.Context, imageRef string, requested gcr.Platform, credentials *authn.AuthConfig) (Platform, string, error) {
	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return Platform{}, "", fmt.Errorf("parse image reference: %w", err)
	}

	desc, err := remote.Get(ref, registryRemoteOptions(ctx, credentials)...)
	if err != nil {
		return Platform{}, "", fmt.Errorf("fetch manifest: %w", ClassifyRegistryError(err))
	}

	var img gcr.Image
	if desc.MediaType.IsIndex() {
		// Index: select the child for the requested platform. WithPlatform on the
		// re-parsed digest ref is correct here because the digest names the index.
		opts := registryRemoteOptions(ctx, credentials)
		opts = append(opts, remote.WithPlatform(requested))
		img, err = remote.Image(ref, opts...)
	} else {
		// Single-arch manifest: the digest already pins the exact image.
		img, err = desc.Image()
	}
	if err != nil {
		return Platform{}, "", fmt.Errorf("resolve image for platform: %w", ClassifyRegistryError(err))
	}

	configFile, err := img.ConfigFile()
	if err != nil {
		return Platform{}, "", fmt.Errorf("get image config: %w", ClassifyRegistryError(err))
	}

	resolvedDigest, err := img.Digest()
	if err != nil {
		return Platform{}, "", fmt.Errorf("get image digest: %w", ClassifyRegistryError(err))
	}

	return Platform{
		OS:           configFile.OS,
		Architecture: configFile.Architecture,
		Variant:      configFile.Variant,
	}.Normalize(), resolvedDigest.String(), nil
}

// pullResult contains the metadata and digest from pulling an image
type pullResult struct {
	Metadata        *containerMetadata
	Manifest        *imageManifestModel
	Digest          string // sha256:abc123...
	CacheHit        bool
	LayerCount      int
	CompressedBytes int64
	Phases          []imageBuildPhaseMeasurement
}

type imageBuildPhaseMeasurement struct {
	Phase    string
	Duration time.Duration
	Status   string
}

// ociImageBundle is the extracted content of one OCI image in the cache.
type ociImageBundle struct {
	Meta            *containerMetadata
	Model           *imageManifestModel
	LayerCount      int
	CompressedBytes int64
}

func (r *pullResult) measure(phase string, operation func() error) error {
	start := time.Now()
	err := operation()
	status := "success"
	if err != nil {
		status = "failed"
	}
	r.Phases = append(r.Phases, imageBuildPhaseMeasurement{
		Phase:    phase,
		Duration: time.Since(start),
		Status:   status,
	})
	return err
}

func (c *ociClient) pullAndExport(ctx context.Context, imageRef, digest, exportDir string) (*pullResult, error) {
	return c.pullAndExportWithAuth(ctx, imageRef, digest, exportDir, nil)
}

func (c *ociClient) pullAndExportWithAuth(ctx context.Context, imageRef, digest, exportDir string, credentials *authn.AuthConfig) (*pullResult, error) {
	return c.pullAndExportWithPlatformAuth(ctx, imageRef, digest, exportDir, vmPlatform(), credentials)
}

func (c *ociClient) pullAndExportWithPlatform(ctx context.Context, imageRef, digest, exportDir string, platform gcr.Platform) (*pullResult, error) {
	return c.pullAndExportWithPlatformAuth(ctx, imageRef, digest, exportDir, platform, nil)
}

func (c *ociClient) pullAndExportWithPlatformAuth(ctx context.Context, imageRef, digest, exportDir string, platform gcr.Platform, credentials *authn.AuthConfig) (*pullResult, error) {
	result, err := c.pullImage(ctx, imageRef, digest, platform, credentials)
	if err != nil {
		return result, err
	}
	return result, c.unpackImage(ctx, result, exportDir)
}

// pullImage puts the image in the OCI cache and reads its metadata.
func (c *ociClient) pullImage(ctx context.Context, imageRef, digest string, platform gcr.Platform, credentials *authn.AuthConfig) (*pullResult, error) {
	// Use a shared OCI layout for all images to enable automatic layer caching
	// The cacheDir itself is the OCI layout root with shared blobs/sha256/ directory
	// The digest is ALWAYS known at this point (from inspectManifest or digest reference)
	layoutTag := digestToLayoutTag(digest)
	result := &pullResult{Digest: digest}

	// Check if this digest is already cached
	cacheLookupStart := time.Now()
	result.CacheHit = c.existsInLayout(layoutTag)
	result.Phases = append(result.Phases, imageBuildPhaseMeasurement{
		Phase:    "oci_cache_lookup",
		Duration: time.Since(cacheLookupStart),
		Status:   "success",
	})
	if !result.CacheHit {
		// Not cached, pull it using digest-based tag
		if err := result.measure("registry_pull", func() error {
			return c.pullToOCILayoutWithPlatformAuth(ctx, imageRef, layoutTag, platform, credentials)
		}); err != nil {
			return result, fmt.Errorf("pull to oci layout: %w", err)
		}
	}
	// If cached, we skip the pull entirely

	// Extract metadata (from cache or freshly pulled)
	var bundle *ociImageBundle
	err := result.measure("metadata_extract", func() error {
		var err error
		bundle, err = c.extractOCIImageBundle(layoutTag)
		return err
	})
	if err != nil {
		return result, fmt.Errorf("extract metadata: %w", err)
	}
	// Reject malformed darwin artifacts before any layer is unpacked.
	if isMacOSMachine(bundle.Meta) {
		if err := validateMacOSMachine(bundle.Meta); err != nil {
			return result, err
		}
	}
	result.Metadata = bundle.Meta
	result.Manifest = bundle.Model
	result.LayerCount = bundle.LayerCount
	result.CompressedBytes = bundle.CompressedBytes
	return result, nil
}

// unpackImage unpacks the layers of a pulled image to exportDir.
func (c *ociClient) unpackImage(ctx context.Context, result *pullResult, exportDir string) error {
	unpack := c.unpackLayers
	if isMacOSMachine(result.Metadata) {
		unpack = c.unpackMachineLayers
	}
	if err := result.measure("layer_unpack", func() error {
		return unpack(ctx, digestToLayoutTag(result.Digest), exportDir)
	}); err != nil {
		return fmt.Errorf("unpack layers: %w", err)
	}
	return nil
}

func (c *ociClient) pullToOCILayout(ctx context.Context, imageRef, layoutTag string) error {
	return c.pullToOCILayoutWithPlatform(ctx, imageRef, layoutTag, vmPlatform())
}

func (c *ociClient) pullToOCILayoutWithPlatform(ctx context.Context, imageRef, layoutTag string, platform gcr.Platform) error {
	return c.pullToOCILayoutWithPlatformAuth(ctx, imageRef, layoutTag, platform, nil)
}

func (c *ociClient) pullToOCILayoutWithPlatformAuth(ctx context.Context, imageRef, layoutTag string, platform gcr.Platform, credentials *authn.AuthConfig) error {
	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return fmt.Errorf("parse image reference: %w", err)
	}

	// Use system authentication (reads from ~/.docker/config.json, etc.)
	// Default retry: only on network errors, max ~1.3s total
	// WithPlatform ensures we pull the correct architecture for multi-arch images
	opts := registryRemoteOptions(ctx, credentials)
	opts = append(opts, remote.WithPlatform(platform))
	img, err := remote.Image(ref, opts...)
	if err != nil {
		// Rate limits fail here immediately (429 is not retried by default)
		return fmt.Errorf("fetch image manifest: %w", ClassifyRegistryError(err))
	}
	if err := refuseMachineOnOtherHost(img); err != nil {
		return err
	}

	err = ocicache.AppendImage(c.cacheDir, img, layoutTag)
	if err != nil {
		return fmt.Errorf("download and write image layers: %w", err)
	}

	return nil
}

func registryRemoteOptions(ctx context.Context, credentials *authn.AuthConfig) []remote.Option {
	opts := []remote.Option{remote.WithContext(ctx)}
	if credentials == nil {
		return append(opts, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	}
	return append(opts, remote.WithAuth(authn.FromConfig(*credentials)))
}

// extractDigest gets the manifest digest from the OCI layout
func (c *ociClient) extractDigest(layoutTag string) (string, error) {
	casEngine, err := dir.Open(c.cacheDir)
	if err != nil {
		return "", fmt.Errorf("open oci layout: %w", err)
	}
	defer casEngine.Close()

	engine := casext.NewEngine(casEngine)

	// Resolve the layout tag in the shared layout
	descriptorPaths, err := engine.ResolveReference(context.Background(), layoutTag)
	if err != nil {
		return "", fmt.Errorf("resolve reference: %w", err)
	}

	if len(descriptorPaths) == 0 {
		return "", fmt.Errorf("no image found in oci layout")
	}

	// Get the manifest descriptor's digest
	digest := descriptorPaths[0].Descriptor().Digest.String()
	return digest, nil
}

// imageByAnnotation finds an image in the OCI layout by its annotation tag.
// This iterates through the index to find the image with matching
// "org.opencontainers.image.ref.name" annotation.
func imageByAnnotation(path layout.Path, layoutTag string) (gcr.Image, error) {
	index, err := path.ImageIndex()
	if err != nil {
		return nil, fmt.Errorf("get image index: %w", err)
	}

	indexManifest, err := index.IndexManifest()
	if err != nil {
		return nil, fmt.Errorf("get index manifest: %w", err)
	}

	// Find the image with matching annotation
	for _, desc := range indexManifest.Manifests {
		if desc.Annotations != nil {
			if refName, ok := desc.Annotations["org.opencontainers.image.ref.name"]; ok {
				if refName == layoutTag {
					return path.Image(desc.Digest)
				}
			}
		}
	}

	return nil, fmt.Errorf("no image found with tag %s", layoutTag)
}

// extractOCIImageBundle reads metadata, the manifest content model, and layer
// stats from the cached OCI layout. Uses go-containerregistry which handles
// both Docker v2 and OCI v1 manifests.
func (c *ociClient) extractOCIImageBundle(layoutTag string) (*ociImageBundle, error) {
	path, err := layout.FromPath(c.cacheDir)
	if err != nil {
		return nil, fmt.Errorf("open oci layout: %w", err)
	}
	img, err := imageByAnnotation(path, layoutTag)
	if err != nil {
		return nil, fmt.Errorf("find image by tag %s: %w", layoutTag, err)
	}
	configFile, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("get config file: %w", err)
	}
	manifest, err := img.Manifest()
	if err != nil {
		return nil, fmt.Errorf("get manifest: %w", err)
	}
	configDigest, err := img.ConfigName()
	if err != nil {
		return nil, fmt.Errorf("get config digest: %w", err)
	}

	meta := containerMetadataFromConfig(configFile)
	model, compressedBytes := manifestModelFromImage(layoutTag, configFile, manifest, configDigest)
	return &ociImageBundle{
		Meta:            meta,
		Model:           model,
		LayerCount:      len(manifest.Layers),
		CompressedBytes: compressedBytes,
	}, nil
}

func containerMetadataFromConfig(configFile *gcr.ConfigFile) *containerMetadata {
	meta := &containerMetadata{
		OS:           configFile.OS,
		Architecture: configFile.Architecture,
		Variant:      configFile.Variant,
		Entrypoint:   configFile.Config.Entrypoint,
		Cmd:          configFile.Config.Cmd,
		Env:          make(map[string]string),
		Labels:       make(map[string]string),
		WorkingDir:   configFile.Config.WorkingDir,
	}
	for _, env := range configFile.Config.Env {
		if key, value, ok := strings.Cut(env, "="); ok {
			meta.Env[key] = value
		}
	}
	for key, value := range configFile.Config.Labels {
		meta.Labels[key] = value
	}
	return meta
}

func manifestModelFromImage(layoutTag string, configFile *gcr.ConfigFile, manifest *gcr.Manifest, configDigest gcr.Hash) (*imageManifestModel, int64) {
	model := &imageManifestModel{
		SchemaVersion: manifestModelSchemaVersion,
		Digest:        digestFromHex(layoutTag),
		MediaType:     string(manifest.MediaType),
		Platform: Platform{
			OS:           configFile.OS,
			Architecture: configFile.Architecture,
			Variant:      configFile.Variant,
		}.String(),
		Config: manifestConfigRef{
			Digest:    configDigest.String(),
			MediaType: string(manifest.Config.MediaType),
			DiffIDs:   make([]string, 0, len(configFile.RootFS.DiffIDs)),
		},
		RootFSType: configFile.RootFS.Type,
		Layers:     make([]layerDescriptor, 0, len(manifest.Layers)),
	}
	for _, diffID := range configFile.RootFS.DiffIDs {
		model.Config.DiffIDs = append(model.Config.DiffIDs, diffID.String())
	}
	var compressedBytes int64
	for i, descriptor := range manifest.Layers {
		compressedBytes += descriptor.Size
		layer := layerDescriptor{
			Digest:    descriptor.Digest.String(),
			Size:      descriptor.Size,
			MediaType: string(descriptor.MediaType),
		}
		if i < len(model.Config.DiffIDs) {
			layer.DiffID = model.Config.DiffIDs[i]
		}
		model.Layers = append(model.Layers, layer)
	}
	return model, compressedBytes
}

// unpackLayers unpacks all OCI layers to a target directory using umoci
// Uses go-containerregistry to get the manifest (handles both Docker v2 and OCI v1)
// then converts it to OCI v1 format for umoci's layer unpacker.
func (c *ociClient) unpackLayers(ctx context.Context, layoutTag, targetDir string) error {
	// Open OCI layout using go-containerregistry (handles Docker v2 and OCI v1)
	path, err := layout.FromPath(c.cacheDir)
	if err != nil {
		return fmt.Errorf("open oci layout: %w", err)
	}

	// Get the image by annotation tag from the layout
	img, err := imageByAnnotation(path, layoutTag)
	if err != nil {
		return fmt.Errorf("find image by tag %s: %w", layoutTag, err)
	}

	// Get manifest from go-containerregistry
	gcrManifest, err := img.Manifest()
	if err != nil {
		return fmt.Errorf("get manifest: %w", err)
	}

	configFile, err := img.ConfigFile()
	if err != nil {
		return fmt.Errorf("get config file: %w", err)
	}
	if err := validateConfigFileForUnpack(layoutTag, gcrManifest, configFile); err != nil {
		return err
	}

	// Convert go-containerregistry manifest to OCI v1.Manifest for umoci
	ociManifest := convertToOCIManifest(gcrManifest)

	// Open the shared OCI layout with umoci for layer unpacking
	casEngine, err := dir.Open(c.cacheDir)
	if err != nil {
		return fmt.Errorf("open oci layout for unpacking: %w", err)
	}
	defer casEngine.Close()

	// Pre-create target directory (umoci needs it to exist)
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return fmt.Errorf("create target dir: %w", err)
	}

	unpackOpts := &layer.UnpackOptions{OnDiskFormat: rootfsOnDiskFormat()}
	err = layer.UnpackRootfs(ctx, casEngine, targetDir, ociManifest, unpackOpts)
	if err != nil {
		return fmt.Errorf("unpack rootfs: %w", err)
	}

	return nil
}

// rootfsOnDiskFormat is how unpackLayers lays out an image rootfs. As root,
// files get the image's owners, device nodes, and file capabilities. Otherwise
// umoci's rootless mode makes the current user own every file and records the
// image owner in a "user.rootlesscontainers" xattr, which exportImageRootfs
// reads back. Rootless mode also replaces device nodes with empty files and
// drops security.* xattrs such as file capabilities.
func rootfsOnDiskFormat() layer.DirRootfs {
	if os.Geteuid() == 0 {
		return layer.DirRootfs{}
	}
	return layer.DirRootfs{
		MapOptions: layer.MapOptions{
			Rootless: true,
			UIDMappings: []rspec.LinuxIDMapping{
				{HostID: uint32(os.Getuid()), ContainerID: 0, Size: 1},
			},
			GIDMappings: []rspec.LinuxIDMapping{
				{HostID: uint32(os.Getgid()), ContainerID: 0, Size: 1},
			},
		},
	}
}

// validateConfigFileForUnpack rejects malformed image configs before calling
// umoci. In particular, we verify that the config blob resolves to a real OCI
// image config, that it declares a layered rootfs, and that rootfs.diff_ids has
// one entry per manifest layer so umoci won't index past the end of the slice.
func validateConfigFileForUnpack(layoutTag string, manifest *gcr.Manifest, configFile *gcr.ConfigFile) error {
	if convertToOCIMediaType(string(manifest.Config.MediaType)) != v1.MediaTypeImageConfig {
		return fmt.Errorf(
			"unpack rootfs: config blob is not correct mediatype %s: %s",
			v1.MediaTypeImageConfig,
			manifest.Config.MediaType,
		)
	}
	if configFile.RootFS.Type != "layers" {
		return fmt.Errorf("unpack rootfs: config: unsupported rootfs.type: %s", configFile.RootFS.Type)
	}
	if len(configFile.RootFS.DiffIDs) != len(manifest.Layers) {
		return fmt.Errorf(
			"unpack rootfs: config rootfs.diff_ids has %d entries but manifest has %d layers for %s",
			len(configFile.RootFS.DiffIDs),
			len(manifest.Layers),
			layoutTag,
		)
	}
	return nil
}

// convertToOCIManifest converts a go-containerregistry manifest to OCI v1.Manifest
// This allows us to use go-containerregistry (which handles both Docker v2 and OCI v1)
// for manifest parsing, while still using umoci for layer unpacking.
// Docker v2 mediatypes are converted to OCI equivalents since umoci expects OCI format.
func convertToOCIManifest(gcrManifest *gcr.Manifest) v1.Manifest {
	// Convert config descriptor with mediatype conversion
	configDesc := v1.Descriptor{
		MediaType:   convertToOCIMediaType(string(gcrManifest.Config.MediaType)),
		Digest:      gcrDigestToOCI(gcrManifest.Config.Digest),
		Size:        gcrManifest.Config.Size,
		Annotations: gcrManifest.Config.Annotations,
	}

	// Convert layer descriptors with mediatype conversion
	layers := make([]v1.Descriptor, len(gcrManifest.Layers))
	for i, layer := range gcrManifest.Layers {
		layers[i] = v1.Descriptor{
			MediaType:   convertToOCIMediaType(string(layer.MediaType)),
			Digest:      gcrDigestToOCI(layer.Digest),
			Size:        layer.Size,
			Annotations: layer.Annotations,
		}
	}

	return v1.Manifest{
		Versioned: specs.Versioned{
			SchemaVersion: int(gcrManifest.SchemaVersion),
		},
		MediaType:   convertToOCIMediaType(string(gcrManifest.MediaType)),
		Config:      configDesc,
		Layers:      layers,
		Annotations: gcrManifest.Annotations,
	}
}

// convertToOCIMediaType converts Docker v2 media types to OCI equivalents.
// Images from Docker Hub often use Docker-specific mediatypes, but umoci
// requires OCI-standard mediatypes for layer unpacking.
func convertToOCIMediaType(mediaType string) string {
	switch mediaType {
	case "application/vnd.docker.distribution.manifest.v2+json":
		return v1.MediaTypeImageManifest
	case "application/vnd.docker.container.image.v1+json":
		return v1.MediaTypeImageConfig
	case "application/vnd.docker.image.rootfs.diff.tar.gzip":
		return v1.MediaTypeImageLayerGzip
	case "application/vnd.docker.image.rootfs.diff.tar.zstd":
		return v1.MediaTypeImageLayerZstd
	case "application/vnd.docker.image.rootfs.diff.tar":
		return v1.MediaTypeImageLayer
	default:
		// If already OCI or unknown, return as-is
		return mediaType
	}
}

// gcrDigestToOCI converts a go-containerregistry digest to OCI digest
func gcrDigestToOCI(d gcr.Hash) digest.Digest {
	return digest.NewDigestFromEncoded(digest.Algorithm(d.Algorithm), d.Hex)
}

type containerMetadata struct {
	OS           string
	Architecture string
	Variant      string
	Entrypoint   []string
	Cmd          []string
	Env          map[string]string
	Labels       map[string]string
	WorkingDir   string
}
