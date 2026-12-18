package images

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/Microsoft/hcsshim/ext4/tar2ext4"
	gcr "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
)

// maxExt4ImageSize bounds the ext4 metadata reserved for an image disk. The
// disk itself is only as large as the image's files.
const maxExt4ImageSize = 256 << 30

// writeExt4Image writes the merged filesystem of a pulled image to an ext4
// disk, taking owners, modes and xattrs from the layer tar headers. Nothing
// is unpacked on the host, so the result does not depend on the host user or
// on whether the host filesystem is case sensitive.
func (c *ociClient) writeExt4Image(ctx context.Context, result *pullResult, diskPath string) (int64, error) {
	path, err := layout.FromPath(c.cacheDir)
	if err != nil {
		return 0, fmt.Errorf("open oci layout: %w", err)
	}
	layoutTag := digestToLayoutTag(result.Digest)
	img, err := imageByAnnotation(path, layoutTag)
	if err != nil {
		return 0, fmt.Errorf("find image by tag %s: %w", layoutTag, err)
	}
	manifest, err := img.Manifest()
	if err != nil {
		return 0, fmt.Errorf("get manifest: %w", err)
	}
	configFile, err := img.ConfigFile()
	if err != nil {
		return 0, fmt.Errorf("get config file: %w", err)
	}
	if err := validateConfigFileForUnpack(layoutTag, manifest, configFile); err != nil {
		return 0, err
	}
	layers, err := img.Layers()
	if err != nil {
		return 0, fmt.Errorf("get layers: %w", err)
	}

	disk, err := os.Create(diskPath)
	if err != nil {
		return 0, fmt.Errorf("create disk: %w", err)
	}
	defer disk.Close()

	reader, writer := io.Pipe()
	flattened := make(chan error, 1)
	go func() {
		err := flattenLayers(ctx, layers, writer)
		writer.CloseWithError(err)
		flattened <- err
	}()
	err = tar2ext4.ConvertTarToExt4(reader, disk, tar2ext4.MaximumDiskSize(maxExt4ImageSize))
	reader.CloseWithError(errors.New("ext4 writer stopped"))
	if flattenErr := <-flattened; flattenErr != nil {
		return 0, fmt.Errorf("read layers: %w", flattenErr)
	}
	if err != nil {
		return 0, fmt.Errorf("write ext4: %w", err)
	}
	if err := disk.Close(); err != nil {
		return 0, fmt.Errorf("close disk: %w", err)
	}
	stat, err := os.Stat(diskPath)
	if err != nil {
		return 0, fmt.Errorf("stat disk: %w", err)
	}
	return stat.Size(), nil
}

// flattenLayers writes the merged filesystem of layers (lowest first) as one
// tar stream. Layers are read top down, so each path is written once, by the
// topmost layer that has it, and whiteouts only need to hide what comes later.
// Hard links are written last, after every possible target.
func flattenLayers(ctx context.Context, layers []gcr.Layer, w io.Writer) error {
	type seenPath struct {
		layer int
		// hides is set for files and whiteouts, which hide lower paths below them.
		hides bool
	}
	seen := make(map[string]seenPath)
	opaque := make(map[string]bool)
	hidden := func(name string) bool {
		for dir := path.Dir(name); ; dir = path.Dir(dir) {
			if seen[dir].hides || opaque[dir] {
				return true
			}
			if dir == "." {
				return false
			}
		}
	}

	tw := tar.NewWriter(w)
	var links []*tar.Header
	for i := len(layers) - 1; i >= 0; i-- {
		var layerOpaque []string
		err := readLayer(ctx, layers[i], func(hdr *tar.Header, content io.Reader) error {
			name := path.Clean(strings.TrimPrefix(hdr.Name, "/"))
			dir, base := path.Split(name)
			dir = path.Clean(dir)
			if base == ".wh..wh..opq" {
				// The directory's own entries in this layer stay visible.
				layerOpaque = append(layerOpaque, dir)
				return nil
			}
			// A path repeated within one layer takes its last entry.
			if s, ok := seen[name]; (ok && s.layer != i) || hidden(name) {
				return nil
			}
			if whited, ok := strings.CutPrefix(base, ".wh."); ok {
				seen[path.Join(dir, whited)] = seenPath{layer: i, hides: true}
				return nil
			}
			seen[name] = seenPath{layer: i, hides: hdr.Typeflag != tar.TypeDir}

			hdr.Name = name
			hdr.Format = tar.FormatPAX
			if hdr.Typeflag == tar.TypeLink {
				hdr.Linkname = path.Clean(strings.TrimPrefix(hdr.Linkname, "/"))
				links = append(links, hdr)
				return nil
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			_, err := io.Copy(tw, content)
			return err
		})
		if err != nil {
			return fmt.Errorf("layer %d: %w", i, err)
		}
		for _, dir := range layerOpaque {
			opaque[dir] = true
		}
	}
	for _, hdr := range links {
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
	}
	return tw.Close()
}

func readLayer(ctx context.Context, l gcr.Layer, entry func(*tar.Header, io.Reader) error) error {
	mediaType, err := l.MediaType()
	if err != nil {
		return fmt.Errorf("get media type: %w", err)
	}
	blob, err := l.Compressed()
	if err != nil {
		return fmt.Errorf("open blob: %w", err)
	}
	defer blob.Close()
	decompressed, closer, err := decompressLayer(contextReader{ctx: ctx, reader: blob}, string(mediaType))
	if err != nil {
		return err
	}
	defer closer.Close()
	tr := tar.NewReader(decompressed)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := entry(hdr, tr); err != nil {
			return err
		}
	}
}
