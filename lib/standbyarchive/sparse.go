package standbyarchive

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"strconv"
)

type extent struct{ offset, size int64 }

// writeSparseHeader writes a GNU sparse 1.0 PAX header and the sparse map entry.
// tar.Writer cannot encode a PAX header, so the header is built as USTAR and its
// type byte is patched. The entry uses FormatGNU: with the default format, sizes
// of 8 GiB and up get a second PAX header that drops the sparse keys.
func writeSparseHeader(tw *tar.Writer, raw io.Writer, f sourceFile) error {
	var pax bytes.Buffer
	pax.WriteString(paxRecord("GNU.sparse.major", "1"))
	pax.WriteString(paxRecord("GNU.sparse.minor", "0"))
	pax.WriteString(paxRecord("GNU.sparse.name", f.Path))
	pax.WriteString(paxRecord("GNU.sparse.realsize", strconv.FormatInt(f.Size, 10)))

	var buf bytes.Buffer
	x := tar.NewWriter(&buf)
	if err := x.WriteHeader(&tar.Header{Name: "PaxHeaders/sparse", Mode: 0600, Size: int64(pax.Len()), Format: tar.FormatUSTAR}); err != nil {
		return err
	}
	if _, err := x.Write(pax.Bytes()); err != nil {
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
	for _, e := range f.extents {
		fmt.Fprintf(&sparseMap, "%d\n%d\n", e.offset, e.size)
	}
	// A trailing zero-length extent keeps the logical EOF past a trailing hole.
	fmt.Fprintf(&sparseMap, "%d\n0\n", f.Size)
	sparseMap.Write(make([]byte, (512-sparseMap.Len()%512)%512))

	hdr := &tar.Header{Name: "GNUSparseFile/" + f.Path, Mode: 0600, Size: f.AllocatedBytes + int64(sparseMap.Len()), Format: tar.FormatGNU}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(sparseMap.Bytes())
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
