package standbyarchive

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"hash"
	"io"
	"os"
	"sort"
	"strconv"
)

type extent struct{ offset, size int64 }

const tarBlockSize = 512

// maxUSTARSize is the largest size a USTAR size field holds. Larger members put
// their size in a PAX record. It is a variable so tests can exercise that path
// with small files.
var maxUSTARSize int64 = 1<<33 - 1

// maxSparseExtents bounds the sparse map. Each extent is at most two 20-digit
// lines, so this many extents stay under the 1 MiB limit that Go's tar reader
// applies to special-file data.
const maxSparseExtents = 16384

// limitExtents merges the closest neighboring extents until at most limit remain.
// A merged gap is archived as data, so the map stays bounded and no byte of
// content is dropped.
func limitExtents(extents []extent, limit int) []extent {
	if len(extents) <= limit {
		return extents
	}
	gap := func(i int) int64 { return extents[i+1].offset - (extents[i].offset + extents[i].size) }
	order := make([]int, len(extents)-1)
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return gap(order[a]) < gap(order[b]) })
	join := make([]bool, len(extents)-1)
	for _, i := range order[:len(extents)-limit] {
		join[i] = true
	}
	out := []extent{extents[0]}
	for i := 1; i < len(extents); i++ {
		if join[i-1] {
			last := &out[len(out)-1]
			last.size = extents[i].offset + extents[i].size - last.offset
			continue
		}
		out = append(out, extents[i])
	}
	return out
}

// encodeSparseMap returns the GNU sparse 1.0 map: the entry count, then offset and
// size pairs, then a zero-length extent at the logical size, padded to a block.
func encodeSparseMap(extents []extent, size int64) []byte {
	var m bytes.Buffer
	fmt.Fprintln(&m, len(extents)+1)
	for _, e := range extents {
		fmt.Fprintf(&m, "%d\n%d\n", e.offset, e.size)
	}
	fmt.Fprintf(&m, "%d\n0\n", size)
	m.Write(make([]byte, (tarBlockSize-m.Len()%tarBlockSize)%tarBlockSize))
	return m.Bytes()
}

// writeSparseEntry writes one GNU sparse 1.0 member to raw, in the layout GNU tar
// writes: a PAX header with the sparse keys, the member header, the sparse map,
// then the data extents. Only the data is hashed. The caller must flush tw first,
// because the member bypasses it.
func writeSparseEntry(ctx context.Context, raw io.Writer, h hash.Hash, src *os.File, file sourceFile) error {
	sparseMap := encodeSparseMap(file.extents, file.Size)
	stored := file.AllocatedBytes + int64(len(sparseMap))

	pax := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", file.Path) + paxRecord("GNU.sparse.realsize", strconv.FormatInt(file.Size, 10))
	memberSize := stored
	if stored > maxUSTARSize {
		pax += paxRecord("size", strconv.FormatInt(stored, 10))
		memberSize = 0
	}
	paxHdr, err := headerBlock(&tar.Header{Name: "PaxHeaders/sparse", Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len(pax))}, tar.TypeXHeader)
	if err != nil {
		return err
	}
	member, err := headerBlock(&tar.Header{Name: "GNUSparseFile.0/" + file.Path, Typeflag: tar.TypeReg, Mode: 0600, Size: memberSize}, tar.TypeReg)
	if err != nil {
		return err
	}

	if _, err := raw.Write(paxHdr); err != nil {
		return err
	}
	if _, err := io.WriteString(raw, pax); err != nil {
		return err
	}
	if _, err := raw.Write(make([]byte, (tarBlockSize-len(pax)%tarBlockSize)%tarBlockSize)); err != nil {
		return err
	}
	if _, err := raw.Write(member); err != nil {
		return err
	}
	if _, err := raw.Write(sparseMap); err != nil {
		return err
	}

	var pos int64
	for _, e := range file.extents {
		if err := hashZeros(ctx, h, e.offset-pos); err != nil {
			return err
		}
		if _, err := io.CopyN(io.MultiWriter(raw, h), contextReader{ctx, io.NewSectionReader(src, e.offset, e.size)}, e.size); err != nil {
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

// headerBlock encodes hdr as one USTAR block whose type byte is flag. tar.Writer
// cannot emit a PAX header on its own, so the block is written as a regular header
// and patched, with its checksum recomputed.
func headerBlock(hdr *tar.Header, flag byte) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr.Format = tar.FormatUSTAR
	if err := tw.WriteHeader(hdr); err != nil {
		return nil, err
	}
	if buf.Len() != tarBlockSize {
		return nil, fmt.Errorf("member %q does not fit a USTAR header", hdr.Name)
	}
	blk := buf.Bytes()
	if flag != tar.TypeReg {
		blk[156] = flag
		copy(blk[148:156], "        ")
		var sum int
		for _, b := range blk {
			sum += int(b)
		}
		copy(blk[148:156], fmt.Sprintf("%06o\x00 ", sum))
	}
	return blk, nil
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
