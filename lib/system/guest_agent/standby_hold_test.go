package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	pb "github.com/kernel/hypeman/lib/guest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func appendHold(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	require.NoError(t, err)
	_, err = f.WriteString(data)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func getHold(t *testing.T, s *guestServer) *pb.GetStandbyHoldResponse {
	t.Helper()
	resp, err := s.GetStandbyHold(context.Background(), &pb.GetStandbyHoldRequest{})
	require.NoError(t, err)
	return resp
}

func TestStandbyHoldMissingFileIsNotHolding(t *testing.T) {
	s := &guestServer{standbyHold: newStandbyHold(filepath.Join(t.TempDir(), "hold"))}
	resp := getHold(t, s)
	assert.False(t, resp.Holding)
	assert.Zero(t, resp.Count)
}

func TestStandbyHoldNoReaderIsNotHolding(t *testing.T) {
	assert.False(t, getHold(t, &guestServer{}).Holding)
}

func TestStandbyHoldRunningSum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hold")
	s := &guestServer{standbyHold: newStandbyHold(path)}

	appendHold(t, path, "+")
	resp := getHold(t, s)
	assert.True(t, resp.Holding)
	assert.EqualValues(t, 1, resp.Count)

	appendHold(t, path, "++\n-x ")
	resp = getHold(t, s)
	assert.True(t, resp.Holding)
	assert.EqualValues(t, 2, resp.Count, "bytes other than + and - are ignored")

	appendHold(t, path, "--")
	resp = getHold(t, s)
	assert.False(t, resp.Holding)
	assert.EqualValues(t, 0, resp.Count)

	appendHold(t, path, "--")
	resp = getHold(t, s)
	assert.False(t, resp.Holding)
	assert.EqualValues(t, 0, resp.Count, "a release with no hold outstanding is ignored")

	appendHold(t, path, "+")
	resp = getHold(t, s)
	assert.True(t, resp.Holding, "a stray release does not cancel a later hold")
	assert.EqualValues(t, 1, resp.Count)
}

func TestStandbyHoldStrayReleaseInOneRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hold")
	appendHold(t, path, "--+")

	resp := getHold(t, &guestServer{standbyHold: newStandbyHold(path)})
	assert.True(t, resp.Holding)
	assert.EqualValues(t, 1, resp.Count)
}

func TestStandbyHoldRecountsReplacedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hold")
	s := &guestServer{standbyHold: newStandbyHold(path)}

	appendHold(t, path, "+++")
	require.EqualValues(t, 3, getHold(t, s).Count)

	require.NoError(t, os.Remove(path))
	resp := getHold(t, s)
	assert.False(t, resp.Holding, "a missing file is not a hold")

	appendHold(t, path, "+")
	resp = getHold(t, s)
	assert.True(t, resp.Holding)
	assert.EqualValues(t, 1, resp.Count, "a recreated file is counted from its start")

	replacement := path + ".new"
	appendHold(t, replacement, "++")
	require.NoError(t, os.Rename(replacement, path))
	assert.EqualValues(t, 2, getHold(t, s).Count, "a replaced file is counted from its start")
}

func TestStandbyHoldRecountsTruncatedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hold")
	s := &guestServer{standbyHold: newStandbyHold(path)}

	appendHold(t, path, "+++")
	require.EqualValues(t, 3, getHold(t, s).Count)

	require.NoError(t, os.Truncate(path, 0))
	appendHold(t, path, "+")
	resp := getHold(t, s)
	assert.True(t, resp.Holding)
	assert.EqualValues(t, 1, resp.Count)
}

func TestStandbyHoldReadsOnlyNewBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hold")
	hold := newStandbyHold(path)

	appendHold(t, path, "+++")
	count, err := hold.read()
	require.NoError(t, err)
	assert.EqualValues(t, 3, count)
	assert.EqualValues(t, 3, hold.offset)

	count, err = hold.read()
	require.NoError(t, err)
	assert.EqualValues(t, 3, count, "rereading without appends changes nothing")

	appendHold(t, path, "-")
	count, err = hold.read()
	require.NoError(t, err)
	assert.EqualValues(t, 2, count)
	assert.EqualValues(t, 4, hold.offset)
}

func TestStandbyHoldRestartRereadsFromStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hold")
	appendHold(t, path, "++-+")

	_, err := newStandbyHold(path).read()
	require.NoError(t, err)

	restarted := &guestServer{standbyHold: newStandbyHold(path)}
	resp := getHold(t, restarted)
	assert.True(t, resp.Holding)
	assert.EqualValues(t, 2, resp.Count)
}

func TestStandbyHoldLargeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hold")
	big := make([]byte, 100_000)
	for i := range big {
		big[i] = '+'
	}
	appendHold(t, path, string(big))
	appendHold(t, path, "-")

	resp := getHold(t, &guestServer{standbyHold: newStandbyHold(path)})
	assert.EqualValues(t, 99_999, resp.Count)
}
