package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeHosts(t *testing.T) {
	require.Equal(t, "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n127.0.1.1 hypeman\n", mergeHosts("", "hypeman"))

	const imageHosts = "# custom hosts\n127.0.0.1 LOCALHOST # keep\n::1 localhost ip6-localhost\n192.0.2.1 registry registry.example"
	merged := mergeHosts(imageHosts, "hypeman")
	require.Equal(t, imageHosts+"\n::1 ip6-loopback\n127.0.1.1 hypeman\n", merged)
	require.Equal(t, merged, mergeHosts(merged, "hypeman"), "merging again changes nothing")
	require.Equal(t, imageHosts+"\n::1 ip6-loopback\n", mergeHosts(imageHosts, "registry"), "an existing entry for the hostname is kept")
}
