package standbyarchive

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type extent struct{ offset, size int64 }

// Go's tar reader understands GNU sparse 1.0, but its writer does not emit it.
// Write its PAX header separately, then use tar.Writer for the packed body.
func writeSparseHeader(tw *tar.Writer, raw io.Writer, f sourceFile) error {
	var pax strings.Builder
	for _, field := range [][2]string{
		{"GNU.sparse.major", "1"}, {"GNU.sparse.minor", "0"},
		{"GNU.sparse.name", f.Path}, {"GNU.sparse.realsize", strconv.FormatInt(f.Size, 10)},
	} {
		record := field[0] + "=" + field[1] + "\n"
		n := len(record) + 2
		for size := len(record) + 1 + len(strconv.Itoa(n)); size != n; size = len(record) + 1 + len(strconv.Itoa(n)) {
			n = size
		}
		fmt.Fprintf(&pax, "%d %s", n, record)
	}
	var buf bytes.Buffer
	x := tar.NewWriter(&buf)
	if err := x.WriteHeader(&tar.Header{Name: "PaxHeaders/sparse", Mode: 0600, Size: int64(pax.Len()), Format: tar.FormatUSTAR}); err != nil {
		return err
	}
	if _, err := io.WriteString(x, pax.String()); err != nil {
		return err
	}
	if err := x.Flush(); err != nil {
		return err
	}
	block := buf.Bytes()[:512]
	block[156] = tar.TypeXHeader
	copy(block[148:156], "        ")
	var checksum int
	for _, b := range block {
		checksum += int(b)
	}
	copy(block[148:156], fmt.Sprintf("%06o\x00 ", checksum))
	if _, err := raw.Write(buf.Bytes()); err != nil {
		return err
	}

	var sparseMap bytes.Buffer
	fmt.Fprintln(&sparseMap, len(f.extents)+1)
	for _, x := range f.extents {
		fmt.Fprintf(&sparseMap, "%d\n%d\n", x.offset, x.size)
	}
	// An ending zero-length extent preserves the logical EOF past a trailing hole.
	fmt.Fprintf(&sparseMap, "%d\n0\n", f.Size)
	sparseMap.Write(make([]byte, (512-sparseMap.Len()%512)%512))
	if err := tw.WriteHeader(&tar.Header{Name: "GNUSparseFile/" + f.Path, Mode: 0600, Size: f.AllocatedBytes + int64(sparseMap.Len())}); err != nil {
		return err
	}
	_, err := tw.Write(sparseMap.Bytes())
	return err
}
