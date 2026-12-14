package jwtauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type peerConn struct {
	net.Conn
	addr net.Addr
}

func (c peerConn) RemoteAddr() net.Addr { return c.addr }

func requestFrom(peer string, xff ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/instances", nil)
	if peer != "" {
		addr := net.TCPAddrFromAddrPort(netip.MustParseAddrPort(peer))
		r = r.WithContext(ConnContext(r.Context(), peerConn{addr: addr}))
	}
	for _, v := range xff {
		r.Header.Add("X-Forwarded-For", v)
	}
	return r
}

func testSources(t *testing.T, hostnames []string, lookup func(context.Context, string) ([]netip.Addr, error)) *callerSources {
	t.Helper()
	s := newCallerSources([]netip.Prefix{netip.MustParsePrefix("10.100.0.0/16")}, hostnames)
	s.interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
			&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("10.100.0.1"), Mask: net.CIDRMask(16, 32)},
		}, nil
	}
	if lookup != nil {
		s.lookup = lookup
	}
	s.refresh()
	return s
}

func TestCallerSources(t *testing.T) {
	s := testSources(t, []string{"api.example.test"}, func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("203.0.113.7")}, nil
	})
	for _, tc := range []struct {
		name, peer string
		xff        []string
		source, ip string
	}{
		{"loopback", "127.0.0.1:5000", nil, SourceLoopback, "127.0.0.1"},
		{"loopback v6", "[::1]:5000", nil, SourceLoopback, "::1"},
		{"host address", "192.0.2.10:5000", nil, SourceHost, "192.0.2.10"},
		{"resolved hostname", "203.0.113.7:5000", nil, SourceHost, "203.0.113.7"},
		{"bridge gateway", "10.100.0.1:5000", nil, SourceHost, "10.100.0.1"},
		{"guest", "10.100.3.4:5000", nil, SourceGuest, "10.100.3.4"},
		{"mapped guest", "[::ffff:10.100.3.4]:5000", nil, SourceGuest, "10.100.3.4"},
		{"remote", "198.51.100.1:5000", nil, SourceRemote, "198.51.100.1"},
		{"no peer", "", nil, SourceUnknown, ""},
		{"proxied remote", "127.0.0.1:5000", []string{"198.51.100.1"}, SourceRemote, "198.51.100.1"},
		{"proxied host", "127.0.0.1:5000", []string{"203.0.113.7"}, SourceHost, "203.0.113.7"},
		{"proxied guest", "127.0.0.1:5000", []string{"10.100.3.4"}, SourceGuest, "10.100.3.4"},
		{"proxy appends rightmost", "127.0.0.1:5000", []string{"127.0.0.1, 198.51.100.1"}, SourceRemote, "198.51.100.1"},
		{"last header wins", "127.0.0.1:5000", []string{"127.0.0.1", "198.51.100.1"}, SourceRemote, "198.51.100.1"},
		{"bad forwarded address", "127.0.0.1:5000", []string{"nope"}, SourceUnknown, ""},
		{"remote cannot claim loopback", "198.51.100.1:5000", []string{"127.0.0.1"}, SourceRemote, "198.51.100.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := requestFrom(tc.peer, tc.xff...)
			// Headers that rewrite r.RemoteAddr upstream must not matter.
			r.Header.Set("X-Real-IP", "127.0.0.1")
			r.RemoteAddr = "127.0.0.1:1"
			source, addr := s.classify(r)
			assert.Equal(t, tc.source, source)
			if tc.ip == "" {
				assert.False(t, addr.IsValid())
			} else {
				assert.Equal(t, tc.ip, addr.String())
			}
		})
	}
}

func TestCallerSourcesKeepResolvedAddressesOnLookupFailure(t *testing.T) {
	fail := false
	s := testSources(t, []string{"api.example.test"}, func(context.Context, string) ([]netip.Addr, error) {
		if fail {
			return nil, errors.New("lookup failed")
		}
		return []netip.Addr{netip.MustParseAddr("203.0.113.7")}, nil
	})
	fail = true
	s.refresh()
	assert.Equal(t, SourceHost, s.classifyAddr(netip.MustParseAddr("203.0.113.7")))
}

func TestCallerSourcesKeepInterfaceAddressesOnListingFailure(t *testing.T) {
	s := testSources(t, nil, nil)
	s.interfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("listing failed") }
	s.refresh()
	assert.Equal(t, SourceHost, s.classifyAddr(netip.MustParseAddr("192.0.2.10")))
}

func TestCallerSourcesLinkLocalPeer(t *testing.T) {
	s := testSources(t, nil, nil)
	linkLocal := netip.MustParseAddr("fe80::1")
	s.interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: linkLocal.AsSlice(), Mask: net.CIDRMask(64, 128)}}, nil
	}
	s.refresh()
	r := httptest.NewRequest(http.MethodGet, "/instances", nil)
	peer := &net.TCPAddr{IP: linkLocal.AsSlice(), Port: 5000, Zone: "eth0"}
	r = r.WithContext(ConnContext(r.Context(), peerConn{addr: peer}))
	source, addr := s.classify(r)
	assert.Equal(t, SourceHost, source)
	assert.Equal(t, "fe80::1", addr.String())
}

func TestCallerSourcesRefreshOnMiss(t *testing.T) {
	s := testSources(t, nil, nil)
	now := time.Now()
	s.now = func() time.Time { return now }
	added := netip.MustParseAddr("192.0.2.99")
	s.interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: added.AsSlice(), Mask: net.CIDRMask(24, 32)}}, nil
	}

	// A fresh set is not reloaded on a miss.
	s.host.Load().loaded = now
	assert.Equal(t, SourceRemote, s.classifyAddr(added))
	assert.False(t, s.refreshing.Load())

	// A stale one is, in the background.
	s.host.Load().loaded = now.Add(-hostAddrRefresh)
	assert.Equal(t, SourceRemote, s.classifyAddr(added))
	require.Eventually(t, func() bool { return s.classifyAddr(added) == SourceHost }, time.Second, time.Millisecond)
}

func TestCallersSubjectLabel(t *testing.T) {
	c := &Callers{subjects: make(map[string]struct{})}
	assert.Equal(t, "none", c.subjectLabel(""))
	assert.Equal(t, "builder-*", c.subjectLabel("builder-abc123"))
	assert.Equal(t, "other", c.subjectLabel(strings.Repeat("a", maxSubjectLabel+1)))
	assert.Equal(t, "other", c.subjectLabel("has space"))
	assert.Equal(t, "other", c.subjectLabel("caf\u00e9"))
	for i := range maxSubjectLabels {
		assert.Equal(t, fmt.Sprintf("user-%d", i), c.subjectLabel(fmt.Sprintf("user-%d", i)))
	}
	assert.Equal(t, "other", c.subjectLabel("one-too-many"))
	assert.Equal(t, "user-0", c.subjectLabel("user-0"), "a subject already labeled keeps its label")
}

func newTestCallers(t *testing.T) (*Callers, *sdkmetric.ManualReader, *bytes.Buffer, *time.Time) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	c, err := NewCallers(provider.Meter("test"), []netip.Prefix{netip.MustParsePrefix("10.100.0.0/16")}, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !c.sources.refreshing.Load() }, time.Second, time.Millisecond)
	now := time.Now()
	c.now = func() time.Time { return now }
	return c, reader, &bytes.Buffer{}, &now
}

func collectCallers(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	counts := map[string]int64{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "hypeman_secret_token_requests_total" {
				continue
			}
			for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
				require.Equal(t, 3, point.Attributes.Len())
				kind, _ := point.Attributes.Value("kind")
				source, _ := point.Attributes.Value("source")
				subject, _ := point.Attributes.Value("subject")
				counts[kind.AsString()+"/"+source.AsString()+"/"+subject.AsString()] = point.Value
			}
		}
	}
	return counts
}

func TestCallersRecord(t *testing.T) {
	c, reader, logs, now := newTestCallers(t)
	log := slog.New(slog.NewJSONHandler(logs, nil))
	record := func(peer, kind, subject string, hasPermissions bool) {
		r := requestFrom(peer)
		r = r.WithContext(logger.AddToContext(r.Context(), log))
		c.record(r, kind, subject, hasPermissions)
	}

	record("127.0.0.1:5000", KindAPI, "metro", false)
	record("127.0.0.1:5000", KindAPI, "metro", false)
	record("10.100.0.5:5000", KindBuilder, "builder-one", false)
	record("10.100.0.6:5000", KindBuilder, "builder-two", false)
	record("198.51.100.1:5000", KindRegistry, "ci", true)

	assert.Equal(t, map[string]int64{
		"api/loopback/metro":      2,
		"builder/guest/builder-*": 2,
		"registry/remote/ci":      1,
	}, collectCallers(t, reader))

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	require.Len(t, lines, 4, "the repeat of a caller within the interval is not logged")
	assert.Contains(t, lines[0], `"msg":"secret-signed token accepted"`)
	assert.Contains(t, lines[0], `"kind":"api","source":"loopback","subject":"metro","has_permissions":false,"client_ip":"127.0.0.1","method":"GET","path":"/instances","suppressed_since_last":0`)
	assert.Contains(t, lines[1], `"subject":"builder-one"`)
	assert.Contains(t, lines[2], `"subject":"builder-two"`)
	assert.Contains(t, lines[3], `"has_permissions":true`)

	logs.Reset()
	*now = now.Add(callerLogInterval)
	record("127.0.0.1:5000", KindAPI, "metro", false)
	assert.Contains(t, logs.String(), `"suppressed_since_last":1`)
}

func TestCallersLogBound(t *testing.T) {
	c, _, logs, now := newTestCallers(t)
	log := slog.New(slog.NewJSONHandler(logs, nil))
	record := func(subject string) bool {
		logs.Reset()
		r := requestFrom("198.51.100.1:5000")
		c.record(r.WithContext(logger.AddToContext(r.Context(), log)), KindAPI, subject, false)
		return logs.Len() > 0
	}
	for i := range maxCallerLogKeys {
		require.True(t, record(fmt.Sprint(i)))
	}
	assert.False(t, record("full"), "no new caller is logged while the table is full")
	*now = now.Add(callerLogInterval)
	assert.True(t, record("full"), "expired entries make room")
	assert.LessOrEqual(t, len(c.logged), maxCallerLogKeys)

	long := strings.Repeat("x", 300)
	*now = now.Add(callerLogInterval)
	require.True(t, record(long))
	assert.Contains(t, logs.String(), strings.Repeat("x", maxLoggedSubject)+`..."`)
	assert.NotContains(t, logs.String(), strings.Repeat("x", maxLoggedSubject+1))
}

func TestNilCallersRecordsNothing(t *testing.T) {
	verifier, err := NewVerifier("a-unique-random-primary", nil, sdkmetric.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	verifier.RecordAccepted(requestFrom("127.0.0.1:5000"), "token", KindAPI, "user", false)
}
