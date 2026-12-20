package images

import (
	"archive/tar"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteExt4ImageFromLayers(t *testing.T) {
	debugfs, err := exec.LookPath("debugfs")
	if err != nil {
		t.Skip("debugfs not available")
	}
	type entry struct {
		header  tar.Header
		content string
	}
	layer := func(entries ...entry) []byte {
		return tarGz(t, func(tw *tar.Writer) {
			for _, e := range entries {
				writeTarEntry(t, tw, &e.header, e.content)
			}
		})
	}
	lower := layer(
		entry{tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0755}, ""},
		entry{tar.Header{Name: "etc/shadow", Typeflag: tar.TypeReg, Mode: 0640, Gid: 42}, "secret"},
		entry{tar.Header{Name: "etc/motd", Typeflag: tar.TypeReg, Mode: 0644}, "lower"},
		entry{tar.Header{Name: "sudo", Typeflag: tar.TypeReg, Mode: 04755}, "sudo"},
		entry{tar.Header{Name: "home/", Typeflag: tar.TypeDir, Mode: 0700, Uid: 1000, Gid: 1000}, ""},
		entry{tar.Header{Name: "home/Data.h", Typeflag: tar.TypeReg, Mode: 0644, Uid: 1000, Gid: 1000}, "upper case"},
		entry{tar.Header{Name: "home/data.h", Typeflag: tar.TypeReg, Mode: 0644, Uid: 1000, Gid: 1000}, "lower case"},
		entry{tar.Header{Name: "home/link", Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: "Data.h", Uid: 1000, Gid: 1000}, ""},
		entry{tar.Header{Name: "gone", Typeflag: tar.TypeReg, Mode: 0644}, "gone"},
		entry{tar.Header{Name: "opaque/", Typeflag: tar.TypeDir, Mode: 0755}, ""},
		entry{tar.Header{Name: "opaque/lower", Typeflag: tar.TypeReg, Mode: 0644}, "lower"},
		entry{tar.Header{Name: "null", Typeflag: tar.TypeChar, Mode: 0666, Devmajor: 1, Devminor: 3}, ""},
		// Hard links whose targets the upper layer deletes or replaces.
		entry{tar.Header{Name: "deleted", Typeflag: tar.TypeReg, Mode: 0644}, "deleted"},
		entry{tar.Header{Name: "deleted-link", Typeflag: tar.TypeLink, Linkname: "deleted"}, ""},
		entry{tar.Header{Name: "replaced", Typeflag: tar.TypeReg, Mode: 0644}, "old"},
		entry{tar.Header{Name: "replaced-link", Typeflag: tar.TypeLink, Linkname: "replaced"}, ""},
		entry{tar.Header{Name: "base", Typeflag: tar.TypeReg, Mode: 0644}, "base"},
	)
	middle := layer(
		entry{tar.Header{Name: "base-link", Typeflag: tar.TypeLink, Linkname: "base"}, ""},
	)
	upper := layer(
		entry{tar.Header{Name: "etc/motd", Typeflag: tar.TypeReg, Mode: 0600}, "upper"},
		entry{tar.Header{Name: ".wh.gone", Typeflag: tar.TypeReg}, ""},
		entry{tar.Header{Name: "opaque/.wh..wh..opq", Typeflag: tar.TypeReg}, ""},
		entry{tar.Header{Name: "opaque/upper", Typeflag: tar.TypeReg, Mode: 0644}, "upper"},
		entry{tar.Header{Name: "sudo-link", Typeflag: tar.TypeLink, Linkname: "sudo"}, ""},
		entry{tar.Header{Name: ".wh.deleted", Typeflag: tar.TypeReg}, ""},
		entry{tar.Header{Name: "replaced", Typeflag: tar.TypeReg, Mode: 0644}, "new"},
		entry{tar.Header{Name: "base", Typeflag: tar.TypeReg, Mode: 0644}, "new"},
	)
	client := ociClientWithImage(t, "ext4", lower, middle, upper)
	diskPath := filepath.Join(t.TempDir(), "rootfs.ext4")
	_, err = client.writeExt4Image(t.Context(), &pullResult{Digest: "sha256:ext4"}, diskPath)
	require.NoError(t, err)

	run := func(command string) string {
		t.Helper()
		var stdout, stderr strings.Builder
		cmd := exec.Command(debugfs, "-R", command, diskPath)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		require.NoError(t, cmd.Run(), command)
		return stdout.String() + stderr.String()
	}
	cat := func(path string) string {
		t.Helper()
		output, err := exec.Command(debugfs, "-R", `cat "`+path+`"`, diskPath).Output()
		require.NoError(t, err, path)
		return string(output)
	}
	stat := regexp.MustCompile(`Inode: (\d+)\s+Type: (\S+)[^\n]*?Mode:\s+0*(\d+)[\s\S]*User:\s+(\d+)\s+Group:\s+(\d+)`)
	check := func(path, kind, mode, uid, gid string) string {
		t.Helper()
		match := stat.FindStringSubmatch(run(`stat "` + path + `"`))
		require.NotNil(t, match, path)
		assert.Equal(t, []string{kind, mode, uid, gid}, match[2:], path)
		return match[1]
	}
	check("/etc/shadow", "regular", "640", "0", "42")
	check("/etc/motd", "regular", "600", "0", "0")
	sudo := check("/sudo", "regular", "4755", "0", "0")
	check("/home", "directory", "700", "1000", "1000")
	check("/home/Data.h", "regular", "644", "1000", "1000")
	check("/home/data.h", "regular", "644", "1000", "1000")
	check("/home/link", "symlink", "777", "1000", "1000")
	check("/null", "character", "666", "0", "0")
	check("/opaque/upper", "regular", "644", "0", "0")
	assert.Equal(t, sudo, check("/sudo-link", "regular", "4755", "0", "0"), "hard link to a lower layer")
	assert.Equal(t, "upper case", cat("/home/Data.h"))
	assert.Equal(t, "lower case", cat("/home/data.h"))
	assert.Equal(t, "upper", cat("/etc/motd"))
	assert.Contains(t, run(`stat "/gone"`), "File not found")
	assert.Contains(t, run(`stat "/opaque/lower"`), "File not found")
	// Hard links keep the content their own layer gave them.
	assert.Equal(t, "deleted", cat("/deleted-link"))
	assert.Contains(t, run(`stat "/deleted"`), "File not found")
	assert.Equal(t, "old", cat("/replaced-link"))
	assert.Equal(t, "new", cat("/replaced"))
	assert.Equal(t, "base", cat("/base-link"))
	assert.Equal(t, "new", cat("/base"))
}

func TestWriteExt4ImageRejectsWriteThroughSymlink(t *testing.T) {
	lower := tarGz(t, func(tw *tar.Writer) {
		writeTarEntry(t, tw, &tar.Header{Name: "usr/lib/", Typeflag: tar.TypeDir, Mode: 0755}, "")
		writeTarEntry(t, tw, &tar.Header{Name: "lib", Typeflag: tar.TypeSymlink, Linkname: "usr/lib"}, "")
	})
	// Tools that append layers without Docker can omit the lib/ directory entry.
	upper := tarGz(t, func(tw *tar.Writer) {
		writeTarEntry(t, tw, &tar.Header{Name: "lib/foo", Typeflag: tar.TypeReg, Mode: 0644}, "foo")
	})
	client := ociClientWithImage(t, "symlink", lower, upper)
	_, err := client.writeExt4Image(t.Context(), &pullResult{Digest: "sha256:symlink"}, filepath.Join(t.TempDir(), "rootfs.ext4"))
	require.ErrorContains(t, err, "lib is not a directory")
}
