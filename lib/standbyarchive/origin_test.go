package standbyarchive

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCanonicalOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://peer.example.com:4973":  "https://peer.example.com:4973",
		"https://peer.example.com:4973/": "https://peer.example.com:4973",
		"https://Peer.Example.com:443":   "https://peer.example.com",
		"https://[::1]:4973":             "https://[::1]:4973",
	} {
		got, err := CanonicalOrigin(raw)
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}
	for _, raw := range []string{
		"http://peer.example.com",
		"https://peer.example.com/path",
		"https://peer.example.com?",
		"https://user@peer.example.com",
		"https://:4973",
		"peer.example.com",
	} {
		_, err := CanonicalOrigin(raw)
		require.Error(t, err, raw)
	}
}
