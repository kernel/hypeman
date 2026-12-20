package images

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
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

	// Files that a higher layer replaces or deletes are kept here while their
	// layer is read, in case a hard link in the same layer still needs them.
	spoolDir, err := os.MkdirTemp(filepath.Dir(diskPath), ".ext4-spool-")
	if err != nil {
		return 0, fmt.Errorf("create spool dir: %w", err)
	}
	defer os.RemoveAll(spoolDir)

	reader, writer := io.Pipe()
	flattened := make(chan error, 1)
	go func() {
		err := flattenLayers(ctx, layers, writer, spoolDir)
		writer.CloseWithError(err)
		flattened <- err
	}()
	convertErr := tar2ext4.ConvertTarToExt4(reader, disk, tar2ext4.MaximumDiskSize(maxExt4ImageSize))
	reader.CloseWithError(errExt4WriterStopped)
	// A writer failure stops the reader with errExt4WriterStopped; report the
	// writer's own error then.
	if err := <-flattened; err != nil && !errors.Is(err, errExt4WriterStopped) {
		return 0, fmt.Errorf("read layers: %w", err)
	}
	if convertErr != nil {
		return 0, fmt.Errorf("write ext4: %w", convertErr)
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

var errExt4WriterStopped = errors.New("ext4 writer stopped")

type spooledFile struct {
	header *tar.Header
	path   string
}

// flattenLayers writes the merged filesystem of layers (lowest first) as one
// tar stream. Layers are read top down, so each path is written once, by the
// topmost layer that has it, and whiteouts only need to hide what comes later.
// Hard links are written last, after every possible target, except links
// whose target a higher layer replaces or deletes: those get a copy of the
// target as their layer had it.
func flattenLayers(ctx context.Context, layers []gcr.Layer, w io.Writer, spoolDir string) error {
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
	// parents are the directories that paths already accepted are written into.
	parents := make(map[string]bool)
	// pending holds hard links, by target, whose target is replaced or deleted
	// above them. The next lower layer with the target supplies its content.
	pending := make(map[string][]*tar.Header)

	tw := tar.NewWriter(w)
	var links []*tar.Header
	write := func(hdr *tar.Header, content io.Reader) error {
		if hdr.Typeflag == tar.TypeLink {
			links = append(links, hdr)
			return nil
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := io.Copy(tw, content)
		return err
	}
	// copyTarget writes target's content under the name of the first link and
	// links the others to it.
	copyTarget := func(target *tar.Header, content io.Reader, links []*tar.Header) error {
		file := *target
		file.Name = links[0].Name
		if err := write(&file, content); err != nil {
			return err
		}
		for _, l := range links[1:] {
			l.Linkname = file.Name
			if err := write(l, nil); err != nil {
				return err
			}
		}
		return nil
	}

	for i := len(layers) - 1; i >= 0; i-- {
		var layerOpaque []string
		spooled := make(map[string]spooledFile)
		// copied maps a target this layer has but a higher layer replaced or
		// deleted to the hard link that now holds its content.
		copied := make(map[string]string)

		link := func(hdr *tar.Header) error {
			if name, ok := copied[hdr.Linkname]; ok {
				hdr.Linkname = name
				return write(hdr, nil)
			}
			if target, ok := spooled[hdr.Linkname]; ok {
				f, err := os.Open(target.path)
				if err != nil {
					return err
				}
				defer f.Close()
				copied[hdr.Linkname] = hdr.Name
				return copyTarget(target.header, f, []*tar.Header{hdr})
			}
			if s, ok := seen[hdr.Linkname]; (ok && s.layer != i) || hidden(hdr.Linkname) {
				pending[hdr.Linkname] = append(pending[hdr.Linkname], hdr)
				return nil
			}
			return write(hdr, nil)
		}
		shadowed := func(hdr *tar.Header, content io.Reader) error {
			if links, ok := pending[hdr.Name]; ok {
				delete(pending, hdr.Name)
				if hdr.Typeflag == tar.TypeLink {
					for _, l := range links {
						l.Linkname = hdr.Linkname
						if err := link(l); err != nil {
							return err
						}
					}
					return nil
				}
				copied[hdr.Name] = links[0].Name
				return copyTarget(hdr, content, links)
			}
			if !hdr.FileInfo().Mode().IsRegular() {
				return nil
			}
			f, err := os.CreateTemp(spoolDir, "")
			if err != nil {
				return err
			}
			defer f.Close()
			spooled[hdr.Name] = spooledFile{header: hdr, path: f.Name()}
			if _, err := io.Copy(f, content); err != nil {
				return err
			}
			return f.Close()
		}

		err := readLayer(ctx, layers[i], func(hdr *tar.Header, content io.Reader) error {
			name := path.Clean(strings.TrimPrefix(hdr.Name, "/"))
			dir, base := path.Split(name)
			dir = path.Clean(dir)
			if base == ".wh..wh..opq" {
				// The directory's own entries in this layer stay visible.
				layerOpaque = append(layerOpaque, dir)
				return nil
			}
			hdr.Name = name
			hdr.Format = tar.FormatPAX
			if hdr.Typeflag == tar.TypeLink {
				hdr.Linkname = path.Clean(strings.TrimPrefix(hdr.Linkname, "/"))
			}
			// A path repeated within one layer takes its last entry.
			s, seenAbove := seen[name]
			if (seenAbove && s.layer != i) || hidden(name) {
				return shadowed(hdr, content)
			}
			if whited, ok := strings.CutPrefix(base, ".wh."); ok {
				seen[path.Join(dir, whited)] = seenPath{layer: i, hides: true}
				return nil
			}
			if !seenAbove && parents[name] && hdr.Typeflag != tar.TypeDir {
				return fmt.Errorf("%s is not a directory, but a higher layer writes beneath it: writing through a symlink from a lower layer is not supported", name)
			}
			seen[name] = seenPath{layer: i, hides: hdr.Typeflag != tar.TypeDir}
			for d := dir; d != "." && !parents[d]; d = path.Dir(d) {
				parents[d] = true
			}
			if hdr.Typeflag == tar.TypeLink {
				return link(hdr)
			}
			return write(hdr, content)
		})
		if err != nil {
			return fmt.Errorf("layer %d: %w", i, err)
		}
		for _, dir := range layerOpaque {
			opaque[dir] = true
		}
		for _, f := range spooled {
			if err := os.Remove(f.path); err != nil {
				return err
			}
		}
	}
	for target, links := range pending {
		return fmt.Errorf("hard link %s: target %s not found in a lower layer", links[0].Name, target)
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
