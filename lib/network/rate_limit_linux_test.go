//go:build linux

package network

import (
	"context"
	"testing"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

func TestUpdateRateLimitsReshapesLiveTAP(t *testing.T) {
	br := enterGuestNetns(t)
	m := &manager{
		paths:              paths.New(t.TempDir()),
		config:             &config.Config{Network: config.NetworkConfig{BridgeName: "br0"}},
		pendingAllocations: make(map[string]pendingAllocation),
	}
	m.setDefaultNetwork(newDefaultNetwork("br0", "10.0.0.0/24", bridgeIP.String()))
	ctx := context.Background()
	require.NoError(t, m.setupBridgeHTB(ctx, "br0", 125_000_000))

	const id = "rateaaaa"
	writeGuestMetadata(t, m, id, guestAIP, "02:00:00:00:0a:0a")
	require.NoError(t, m.RecreateAllocation(ctx, id, 0, 0))
	tap, err := netlink.LinkByName(GenerateTAPName(id))
	require.NoError(t, err)

	require.NoError(t, m.UpdateRateLimits(ctx, id, 10_000_000, 5_000_000))
	assert.Equal(t, uint64(10_000_000), tapTBFRate(t, tap))
	classID := m.loadClassID(id)
	require.NotEmpty(t, classID)
	assert.Equal(t, uint64(5_000_000), bridgeClassRate(t, br, tap))

	// A create-time request queued before the update must not land on top of it.
	staleGen := m.nextRateLimitGen(id)
	require.NoError(t, m.UpdateRateLimits(ctx, id, 20_000_000, 8_000_000))
	m.applyRateLimitAsync(ctx, rateLimitRequest{
		instanceID:  id,
		tapName:     tap.Attrs().Name,
		bridgeName:  "br0",
		downloadBps: 10_000_000,
		uploadBps:   5_000_000,
		gen:         staleGen,
	})
	assert.Equal(t, uint64(20_000_000), tapTBFRate(t, tap))
	assert.Equal(t, uint64(8_000_000), bridgeClassRate(t, br, tap))
	assert.Equal(t, classID, m.loadClassID(id), "upload class changed in place")

	require.NoError(t, m.UpdateRateLimits(ctx, id, 0, 0))
	assert.Zero(t, tapTBFRate(t, tap))
	assert.Zero(t, bridgeClassRate(t, br, tap))
	assert.Empty(t, m.loadClassID(id))
}

// tapTBFRate returns the rate of the TBF qdisc on the TAP, or zero if none.
func tapTBFRate(t *testing.T, tap netlink.Link) uint64 {
	t.Helper()
	qdiscs, err := netlink.QdiscList(tap)
	require.NoError(t, err)
	for _, q := range qdiscs {
		if tbf, ok := q.(*netlink.Tbf); ok {
			return tbf.Rate
		}
	}
	return 0
}

// bridgeClassRate returns the rate of the bridge HTB class the TAP's traffic is
// filtered into, or zero if no filter matches the TAP.
func bridgeClassRate(t *testing.T, br netlink.Link, tap netlink.Link) uint64 {
	t.Helper()
	filters, err := listBridgeFilters(br.Attrs().Name)
	require.NoError(t, err)
	var flowIDs []string
	for _, f := range filters {
		if f.rtIif == tap.Attrs().Index {
			flowIDs = append(flowIDs, f.flowID)
		}
	}
	if len(flowIDs) == 0 {
		return 0
	}
	require.Len(t, flowIDs, 1, "TAP has more than one bridge filter")

	classes, err := netlink.ClassList(br, 0)
	require.NoError(t, err)
	for _, c := range classes {
		htb, ok := c.(*netlink.HtbClass)
		if ok && netlink.HandleStr(htb.Handle) == flowIDs[0] {
			return htb.Rate
		}
	}
	t.Fatalf("no HTB class %s on bridge", flowIDs[0])
	return 0
}
