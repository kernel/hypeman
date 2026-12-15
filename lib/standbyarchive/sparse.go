package standbyarchive

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"hash"
	"io"
	"strconv"
)

type extent struct{ offset, size int64 }

// BlockSize is the granularity of sparse extents. The writer widens each extent
// to whole blocks, so a reader that skips all-zero blocks, aligned to the file,
// never stores more than AllocatedBytes.
const BlockSize = 4096

// alignExtents widens each extent to whole BlockSize blocks, clamped to size, and
// merges extents that then touch or overlap.
func alignExtents(extents []extent, size int64) []extent {
	out := make([]extent, 0, len(extents))
	for _, x := range extents {
		start := x.offset / BlockSize * BlockSize
		end := min((x.offset+x.size+BlockSize-1)/BlockSize*BlockSize, size)
		if n := len(out); n > 0 && start <= out[n-1].offset+out[n-1].size {
			out[n-1].size = max(out[n-1].size, end-out[n-1].offset)
			continue
		}
		out = append(out, extent{start, end - start})
	}
	return out
}

const tarBlockSize = 512

// maxUSTARSize is the largest size a USTAR size field holds. Larger members put
// their size in a PAX record. It is a variable so tests can exercise that path
// with small files.
var maxUSTARSize int64 = 1<<33 - 1

// maxSparseExtents bounds the sparse map. Each extent is at most two 20-digit
// lines, so this many stay under the 1 MiB limit Go's tar reader puts on the map.
// A file with more extents is archived dense.
const maxSparseExtents = 16384

// writeSparseEntry writes one GNU sparse 1.0 member to raw, in the layout GNU tar
// writes: a PAX header with the sparse keys, the member header, the sparse map,
// then the data extents. Only the data is hashed.
func writeSparseEntry(ctx context.Context, raw io.Writer, h hash.Hash, file sourceFile) error {
	// The map is the entry count, offset and size pairs, then a zero-length
	// extent at the logical size, padded to a block.
	var sparseMap bytes.Buffer
	fmt.Fprintln(&sparseMap, len(file.extents)+1)
	for _, e := range file.extents {
		fmt.Fprintf(&sparseMap, "%d\n%d\n", e.offset, e.size)
	}
	fmt.Fprintf(&sparseMap, "%d\n0\n", file.Size)
	sparseMap.Write(make([]byte, (tarBlockSize-sparseMap.Len()%tarBlockSize)%tarBlockSize))
	stored := file.AllocatedBytes + int64(sparseMap.Len())

	pax := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", file.Path) + paxRecord("GNU.sparse.realsize", strconv.FormatInt(file.Size, 10))
	memberSize := stored
	if stored > maxUSTARSize {
		pax += paxRecord("size", strconv.FormatInt(stored, 10))
		memberSize = 0
	}
	// tar.Writer cannot write a PAX header itself, so it goes in as a regular
	// USTAR entry whose type byte and checksum are patched afterwards.
	var hdr bytes.Buffer
	x := tar.NewWriter(&hdr)
	err := x.WriteHeader(&tar.Header{Name: "PaxHeaders/sparse", Mode: 0600, Size: int64(len(pax)), Format: tar.FormatUSTAR})
	if err == nil {
		_, err = io.WriteString(x, pax)
	}
	if err == nil {
		err = x.WriteHeader(&tar.Header{Name: "GNUSparseFile.0/" + file.Path, Mode: 0600, Size: memberSize, Format: tar.FormatUSTAR})
	}
	if err != nil {
		return err
	}
	blk := hdr.Bytes()[:tarBlockSize]
	blk[156] = tar.TypeXHeader
	copy(blk[148:156], "        ")
	var sum int
	for _, b := range blk {
		sum += int(b)
	}
	copy(blk[148:156], fmt.Sprintf("%06o\x00 ", sum))
	hdr.Write(sparseMap.Bytes())
	if _, err := raw.Write(hdr.Bytes()); err != nil {
		return err
	}

	var pos int64
	for _, e := range file.extents {
		if err := hashZeros(ctx, h, e.offset-pos); err != nil {
			return err
		}
		if _, err := io.CopyN(io.MultiWriter(raw, h), contextReader{ctx, io.NewSectionReader(file.f, e.offset, e.size)}, e.size); err != nil {
			return err
		}
		pos = e.offset + e.size
	}
	if err := hashZeros(ctx, h, file.Size-pos); err != nil {
		return err
	}
	_, err = raw.Write(make([]byte, (tarBlockSize-stored%tarBlockSize)%tarBlockSize))
	return err
}

// paxRecord encodes one PAX record. The leading length counts the whole record,
// including its own decimal digits.
func paxRecord(key, value string) string {
	body := len(" =\n") + len(key) + len(value)
	n := body + 1
	for n != body+len(strconv.Itoa(n)) {
		n = body + len(strconv.Itoa(n))
	}
	return fmt.Sprintf("%d %s=%s\n", n, key, value)
}

var zeroChunk [1 << 20]byte

// hashZeros feeds n zero bytes to h, covering a sparse hole without reading it.
// It checks ctx between chunks, so a large hole cannot hold a canceled export.
func hashZeros(ctx context.Context, h hash.Hash, n int64) error {
	for n > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		k := min(n, int64(len(zeroChunk)))
		h.Write(zeroChunk[:k])
		n -= k
	}
	return nil
}
