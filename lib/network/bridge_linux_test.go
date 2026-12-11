//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

func TestTAPReleaseRequiresUnambiguousOwner(t *testing.T) {
	const child = "abcdefgh-child"
	p := paths.New(t.TempDir())
	m := &manager{paths: p}
	tap := GenerateTAPName(child)
	live := func() ([]net.Interface, error) { return []net.Interface{{Name: tap}}, nil }

	remove, err := m.canRemoveTAP(child, tap, live)
	require.NoError(t, err)
	require.True(t, remove)

	require.NoError(t, os.MkdirAll(p.InstanceDir("abcdefgh-source"), 0755))
	remove, err = m.canRemoveTAP(child, tap, live)
	require.ErrorContains(t, err, "also matches guest abcdefgh-source")
	require.False(t, remove)

	remove, err = m.canRemoveTAP(child, tap, func() ([]net.Interface, error) { return nil, nil })
	require.NoError(t, err)
	require.False(t, remove)
}

func TestTAPOwnerCanReleaseBeforeUnallocatedForkIsDeleted(t *testing.T) {
	const owner, other = "abcdefgh-owner", "abcdefgh-other"
	p := paths.New(t.TempDir())
	m := &manager{paths: p}
	require.NoError(t, os.MkdirAll(p.InstanceDir(other), 0755))
	tap := GenerateTAPName(owner)
	live := func() ([]net.Interface, error) { return []net.Interface{{Name: tap}}, nil }
	for _, tc := range []struct {
		record    string
		removable bool
	}{
		{`{"Id":"abcdefgh-other","fork_pending":true,"fork_tap_unallocated":true}`, true},
		{`{"Id":"abcdefgh-other","fork_pending":true}`, false},
		{`{"Id":"foreign","fork_pending":true,"fork_tap_unallocated":true}`, false},
		{`{`, false},
	} {
		require.NoError(t, os.WriteFile(p.InstanceMetadata(other), []byte(tc.record), 0600))
		ok, err := m.canRemoveTAP(owner, tap, live)
		require.Equal(t, tc.removable, ok)
		require.Equal(t, tc.removable, err == nil)
		require.Error(t, m.checkTAPAvailable(owner, tap), "allocation never ignores a colliding directory")
	}
}

func TestTAPReservationRefusesCollidingGuestWithoutAllocation(t *testing.T) {
	p := paths.New(t.TempDir())
	require.NoError(t, os.MkdirAll(p.InstanceDir("abcdefgh-source"), 0755))
	m := &manager{paths: p, config: &config.Config{}}
	nw := newDefaultNetwork("br-test", "10.10.10.0/30", "10.10.10.1")
	_, err := m.reserveAllocationIdentityLocked(t.Context(), nw, AllocateRequest{InstanceID: "abcdefgh-child", InstanceName: "child"})
	require.ErrorContains(t, err, "also matches guest abcdefgh-source")
	require.Empty(t, m.pendingAllocations)
}

func TestCreateAllocationRecordsOnlyAcceptedTAPNames(t *testing.T) {
	p := paths.New(t.TempDir())
	m := &manager{paths: p, config: &config.Config{}}
	m.setDefaultNetwork(newDefaultNetwork("br-test", "10.10.10.0/30", "10.10.10.1"))
	const owner = "abcdefgh-owner"
	require.NoError(t, os.MkdirAll(p.InstanceDir(owner), 0755))
	writeErr := errors.New("cannot record network reservation")
	calls := 0
	req := AllocateRequest{InstanceID: "abcdefgh-child", InstanceName: "child", BeforeCreateTAP: func(*NetworkConfig) error {
		calls++
		return writeErr
	}}
	_, err := m.CreateAllocation(t.Context(), req)
	require.ErrorContains(t, err, "also matches guest "+owner)
	require.Zero(t, calls)
	require.NoError(t, os.Remove(p.InstanceDir(owner)))
	_, err = m.CreateAllocation(t.Context(), req)
	require.ErrorIs(t, err, writeErr)
	require.Equal(t, 1, calls)
	require.Empty(t, m.pendingAllocations, "a rejected write must not reserve an address")
}

func TestParseBridgeFilters(t *testing.T) {
	output := `filter parent 1: protocol all pref 1 basic chain 0
filter parent 1: protocol all pref 1 basic chain 0 handle 0x1 flowid 1:a3f2
  meta(rt_iif eq 42)
filter parent 1: protocol all pref 1 basic chain 0 handle 0x2 flowid 1:b001
  meta(rt_iif eq 57)
filter parent 1: protocol all pref 1 basic chain 0 handle 0x3 flowid 1:000c
`

	assert.Equal(t, []bridgeFilter{
		{handle: "0x1", flowID: "1:a3f2", rtIif: 42},
		{handle: "0x2", flowID: "1:b001", rtIif: 57},
		{handle: "0x3", flowID: "1:000c", rtIif: -1},
	}, parseBridgeFilters(output))
}

func TestParseBridgeFiltersEmpty(t *testing.T) {
	assert.Empty(t, parseBridgeFilters(""))
}

func TestCountBridgeHTBClassesExcludesRoot(t *testing.T) {
	output := `class htb 1:1 root rate 100Mbit ceil 100Mbit burst 1600b cburst 1600b
class htb 1:a3f2 parent 1:1 leaf e001: prio 1 rate 1Mbit ceil 1Mbit burst 1600b cburst 1600b
class htb 1:b001 parent 1:1 leaf e002: prio 1 rate 1Mbit ceil 1Mbit burst 1600b cburst 1600b
`

	assert.Equal(t, int64(2), countBridgeHTBClasses(parseBridgeClasses(output)))
}

func TestPlanOrphanedBridgeTC(t *testing.T) {
	staleFilters, staleClasses, safe := planOrphanedBridgeTC(
		map[int]bool{42: true},
		[]bridgeFilter{
			{handle: "0x1", flowID: "1:a3f2", rtIif: 42},
			{handle: "0x2", flowID: "1:b001", rtIif: 57},
			{handle: "0x3", flowID: "1:000c", rtIif: -1},
		},
		[]string{"1:1", "1:a3f2", "1:b001", "1:000c", "1:9999"},
	)

	assert.True(t, safe)
	assert.Equal(t, []bridgeFilter{
		{handle: "0x2", flowID: "1:b001", rtIif: 57},
	}, staleFilters)
	assert.Equal(t, []string{"1:b001", "1:9999"}, staleClasses)
}

func TestPlanOrphanedBridgeTCBailsWhenNoRTIIFParses(t *testing.T) {
	staleFilters, staleClasses, safe := planOrphanedBridgeTC(
		map[int]bool{42: true},
		[]bridgeFilter{{handle: "0x1", flowID: "1:a3f2", rtIif: -1}},
		[]string{"1:a3f2"},
	)

	assert.False(t, safe)
	assert.Nil(t, staleFilters)
	assert.Nil(t, staleClasses)
}

func TestRetryNetlinkDumpRetriesInterruptedDump(t *testing.T) {
	interrupts := 2
	calls := 0
	err := retryNetlinkDump(func() error {
		calls++
		if calls <= interrupts {
			return netlink.ErrDumpInterrupted
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, interrupts+1, calls)
}

func TestRetryNetlinkDumpReturnsOtherErrorsImmediately(t *testing.T) {
	calls := 0
	errBoom := errors.New("boom")
	err := retryNetlinkDump(func() error {
		calls++
		return errBoom
	})

	require.ErrorIs(t, err, errBoom)
	assert.Equal(t, 1, calls)
}

func TestRetryNetlinkDumpGivesUpAfterBudget(t *testing.T) {
	calls := 0
	err := retryNetlinkDump(func() error {
		calls++
		return netlink.ErrDumpInterrupted
	})

	require.ErrorIs(t, err, netlink.ErrDumpInterrupted)
	assert.Equal(t, netlinkDumpRetryCount, calls)
}

func TestForgetNeighborDropsReusedAddressEntry(t *testing.T) {
	bridge := newNeighborTestBridge(t)
	ip := net.ParseIP("198.51.100.7").To4()
	addStaleNeighbor(t, bridge, ip)
	require.True(t, hasUsableNeighbor(t, bridge, ip))

	m := &manager{}
	require.NoError(t, m.forgetNeighbor(bridge.Name, ip.String()))
	assert.False(t, hasUsableNeighbor(t, bridge, ip))

	require.NoError(t, m.forgetNeighbor(bridge.Name, ip.String()), "a missing entry is not an error")
	assert.Error(t, m.forgetNeighbor("hm-no-such-bridge", ip.String()))
	assert.Error(t, m.forgetNeighbor(bridge.Name, "not-an-address"))
}

// A new guest must not inherit the neighbor entry of whichever guest held its
// address before: the host would keep sending to the old MAC.
func TestCreateAllocationPinsNeighborOfReusedAddress(t *testing.T) {
	bridge := newNeighborTestBridge(t)
	const subnet = "198.51.100.0/29"
	var candidates []net.IP
	for last := byte(2); last <= 6; last++ {
		ip := net.IPv4(198, 51, 100, last).To4()
		candidates = append(candidates, ip)
		addStaleNeighbor(t, bridge, ip)
	}

	m := &manager{
		paths:              paths.New(t.TempDir()),
		config:             &config.Config{Network: config.NetworkConfig{BridgeName: bridge.Name}},
		pendingAllocations: make(map[string]pendingAllocation),
	}
	m.setDefaultNetwork(newDefaultNetwork(bridge.Name, subnet, "198.51.100.1"))

	// The TAP is named after the first eight characters of the instance ID.
	instanceID := fmt.Sprintf("n%07d", os.Getpid())
	allocated, err := m.CreateAllocation(context.Background(), AllocateRequest{InstanceID: instanceID, InstanceName: instanceID})
	require.NoError(t, err)
	t.Cleanup(func() {
		if tap, err := netlink.LinkByName(allocated.TAPDevice); err == nil {
			_ = netlink.LinkDel(tap)
		}
	})

	mac, err := net.ParseMAC(allocated.MAC)
	require.NoError(t, err)
	for _, ip := range candidates {
		if ip.String() == allocated.IP {
			assertPinned(t, bridge, ip, mac)
		} else {
			assert.True(t, hasUsableNeighbor(t, bridge, ip), "neighbor entry for %s", ip)
		}
	}
}

func newNeighborTestBridge(t *testing.T) *netlink.Bridge {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("managing neighbor entries requires CAP_NET_ADMIN")
	}
	bridge := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: fmt.Sprintf("hmn%d", os.Getpid())}}
	require.NoError(t, netlink.LinkAdd(bridge))
	t.Cleanup(func() { _ = netlink.LinkDel(bridge) })

	// The kernel drops every neighbor entry of a bridge whose address changes
	// or that has no carrier when a port is added. Pin the address and give
	// the bridge a running port, like a host with guests has, so only the
	// entry under test goes away. The TAP has carrier while this process
	// holds it open.
	address, err := net.ParseMAC("02:00:00:00:00:01")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetHardwareAddr(bridge, address))
	port := &netlink.Tuntap{
		LinkAttrs:  netlink.LinkAttrs{Name: fmt.Sprintf("hmp%d", os.Getpid())},
		Mode:       netlink.TUNTAP_MODE_TAP,
		Queues:     1,
		NonPersist: true,
	}
	require.NoError(t, netlink.LinkAdd(port))
	t.Cleanup(func() {
		for _, fd := range port.Fds {
			_ = fd.Close()
		}
	})
	require.NoError(t, netlink.LinkSetMaster(port, bridge))
	require.NoError(t, netlink.LinkSetUp(port))
	require.NoError(t, netlink.LinkSetUp(bridge))
	return bridge
}

func addStaleNeighbor(t *testing.T, bridge *netlink.Bridge, ip net.IP) {
	t.Helper()
	previousOwner, err := net.ParseMAC("02:00:00:aa:bb:cc")
	require.NoError(t, err)
	require.NoError(t, netlink.NeighSet(&netlink.Neigh{
		LinkIndex:    bridge.Attrs().Index,
		Family:       netlink.FAMILY_V4,
		State:        netlink.NUD_STALE,
		IP:           ip,
		HardwareAddr: previousOwner,
	}))
}

func hasUsableNeighbor(t *testing.T, bridge *netlink.Bridge, ip net.IP) bool {
	t.Helper()
	var neighbors []netlink.Neigh
	require.NoError(t, retryNetlinkDump(func() error {
		var err error
		neighbors, err = netlink.NeighList(bridge.Attrs().Index, netlink.FAMILY_V4)
		return err
	}))
	for _, neighbor := range neighbors {
		if neighbor.IP.Equal(ip) && neighbor.State != netlink.NUD_FAILED {
			return true
		}
	}
	return false
}

func TestDeriveBridgeMAC(t *testing.T) {
	mac1 := deriveBridgeMAC("vmbr0", "172.30.0.0/16")
	mac2 := deriveBridgeMAC("vmbr0", "172.30.0.0/16")
	assert.Equal(t, mac1, mac2, "bridge MAC should be deterministic")
	require.Len(t, mac1, 6)
	assert.Equal(t, byte(0x02), mac1[0]&0x03, "bridge MAC should be locally administered and unicast")
	assert.False(t, mac1[0] == 0x02 && mac1[1] == 0x00 && mac1[2] == 0x00, "bridge MAC must not collide with guest MAC prefix")

	diffName := deriveBridgeMAC("vmbr1", "172.30.0.0/16")
	diffSubnet := deriveBridgeMAC("vmbr0", "10.102.0.0/16")
	assert.NotEqual(t, mac1, diffName)
	assert.NotEqual(t, mac1, diffSubnet)
}

func TestForwardRuleMatchesOutput(t *testing.T) {
	output := `Chain FORWARD (policy ACCEPT 0 packets, 0 bytes)
num   pkts bytes target     prot opt in     out     source               destination
1        0     0 ACCEPT     all  --  br1    eth0    0.0.0.0/0            0.0.0.0/0            ctstate NEW,RELATED,ESTABLISHED /* hypeman-fwd-out-br1 */
2        0     0 ACCEPT     all  --  eth0   br1     0.0.0.0/0            0.0.0.0/0            ctstate RELATED,ESTABLISHED /* hypeman-fwd-in-br1 */
3        0     0 DROP       all  --  br1    br1     0.0.0.0/0            0.0.0.0/0            /* hypeman-fwd-isolate-br1 */
4        0     0 DROP       all  --  br10   br10    0.0.0.0/0            0.0.0.0/0            /* hypeman-fwd-isolate-br10 */
`

	assert.True(t, forwardRuleMatchesOutput(output, "br1", "eth0", "ACCEPT", "hypeman-fwd-out-br1", 1))
	assert.True(t, forwardRuleMatchesOutput(output, "eth0", "br1", "ACCEPT", "hypeman-fwd-in-br1", 2))
	assert.True(t, forwardRuleMatchesOutput(output, "br1", "br1", "DROP", "hypeman-fwd-isolate-br1", 3))
	assert.True(t, forwardRuleMatchesOutput(output, "br10", "br10", "DROP", "hypeman-fwd-isolate-br10", 4))

	// Wrong position, target, or interfaces must not match.
	assert.False(t, forwardRuleMatchesOutput(output, "br1", "br1", "DROP", "hypeman-fwd-isolate-br1", 2))
	assert.False(t, forwardRuleMatchesOutput(output, "br1", "br1", "ACCEPT", "hypeman-fwd-isolate-br1", 3))
	assert.False(t, forwardRuleMatchesOutput(output, "br1", "eth0", "DROP", "hypeman-fwd-isolate-br1", 3))

	// Exact comment matching: br1 must not match br10's rule even if br1's own rule is absent.
	onlyBr10 := `Chain FORWARD (policy ACCEPT 0 packets, 0 bytes)
num   pkts bytes target     prot opt in     out     source               destination
3        0     0 DROP       all  --  br1    br1     0.0.0.0/0            0.0.0.0/0            /* hypeman-fwd-isolate-br10 */
`
	assert.False(t, forwardRuleMatchesOutput(onlyBr10, "br1", "br1", "DROP", "hypeman-fwd-isolate-br1", 3))

	// Duplicate comment entries must trigger cleanup/reinsertion.
	duplicated := output + "5        0     0 DROP       all  --  br1    br1     0.0.0.0/0            0.0.0.0/0            /* hypeman-fwd-isolate-br1 */\n"
	assert.False(t, forwardRuleMatchesOutput(duplicated, "br1", "br1", "DROP", "hypeman-fwd-isolate-br1", 3))
}

// enterIsolatedNetns creates a throwaway network namespace with ip_forward=1
// and a veth uplink interface so bridge and iptables tests cannot affect host state.
func enterIsolatedNetns(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("Skipping test that requires root")
	}

	runtime.LockOSThread()
	orig, err := netns.Get()
	require.NoError(t, err)
	ns, err := netns.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, netns.Set(orig))
		ns.Close()
		orig.Close()
		runtime.UnlockOSThread()
	})

	require.NoError(t, os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644))
	uplink := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "eth0"}, PeerName: "eth0-peer"}
	require.NoError(t, netlink.LinkAdd(uplink))
	require.NoError(t, netlink.LinkSetUp(uplink))
	peer, err := netlink.LinkByName("eth0-peer")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(peer))
	require.NoError(t, netlink.AddrAdd(uplink, &netlink.Addr{
		IPNet: &net.IPNet{IP: net.IPv4(192, 0, 2, 2), Mask: net.CIDRMask(24, 32)},
	}))
}

func TestCreateBridgeSetsFixedMACAndPreservesExisting(t *testing.T) {
	enterIsolatedNetns(t)
	ctx := context.Background()

	const bridgeName = "vmbr0"
	const subnet = "172.30.0.0/16"
	const gateway = "172.30.0.1"

	m := &manager{
		config: &config.Config{
			Network: config.NetworkConfig{
				BridgeName:      bridgeName,
				SubnetCIDR:      subnet,
				UplinkInterface: "eth0",
			},
		},
	}

	require.NoError(t, m.createBridge(ctx, bridgeName, gateway, subnet))

	br, err := netlink.LinkByName(bridgeName)
	require.NoError(t, err)
	wantMAC := deriveBridgeMAC(bridgeName, subnet)
	assert.Equal(t, wantMAC, br.Attrs().HardwareAddr)

	// Pin a permanent neighbor entry, then churn a port with a strictly lower
	// MAC. If the bridge had a random MAC (NET_ADDR_RANDOM), Linux would adopt
	// the port's lower MAC and flush the permanent neighbor entry.
	guestIP := net.IPv4(172, 30, 0, 2).To4()
	guestMAC := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x02}
	require.NoError(t, m.pinNeighbor(br, guestIP, guestMAC))

	port := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: "p-low", HardwareAddr: net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x01}},
		PeerName:  "g-low",
	}
	require.NoError(t, netlink.LinkAdd(port))
	require.NoError(t, netlink.LinkSetMaster(port, br))
	require.NoError(t, netlink.LinkSetUp(port))
	peer, err := netlink.LinkByName("g-low")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(peer))

	brAfterAdd, err := netlink.LinkByName(bridgeName)
	require.NoError(t, err)
	assert.Equal(t, wantMAC, brAfterAdd.Attrs().HardwareAddr, "bridge MAC must not drift when port with lower MAC is attached")
	assertPinned(t, brAfterAdd, guestIP, guestMAC)

	require.NoError(t, netlink.LinkDel(port))
	brAfterDel, err := netlink.LinkByName(bridgeName)
	require.NoError(t, err)
	assert.Equal(t, wantMAC, brAfterDel.Attrs().HardwareAddr, "bridge MAC must not drift when port is removed")
	assertPinned(t, brAfterDel, guestIP, guestMAC)

	// Existing bridges must keep their MAC on restart so live neighbor entries
	// and guests' cached gateway MACs are not invalidated.
	existingMAC := net.HardwareAddr{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	existingBr := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "vmbr1", HardwareAddr: existingMAC}}
	require.NoError(t, netlink.LinkAdd(existingBr))
	require.NoError(t, netlink.LinkSetUp(existingBr))
	require.NoError(t, netlink.AddrAdd(existingBr, &netlink.Addr{
		IPNet: &net.IPNet{IP: net.IPv4(172, 31, 0, 1), Mask: net.CIDRMask(16, 32)},
	}))

	mExisting := &manager{
		config: &config.Config{
			Network: config.NetworkConfig{
				BridgeName:      "vmbr1",
				SubnetCIDR:      "172.31.0.0/16",
				UplinkInterface: "eth0",
			},
		},
	}
	require.NoError(t, mExisting.createBridge(ctx, "vmbr1", "172.31.0.1", "172.31.0.0/16"))

	gotExisting, err := netlink.LinkByName("vmbr1")
	require.NoError(t, err)
	assert.Equal(t, existingMAC, gotExisting.Attrs().HardwareAddr, "existing bridge MAC must not be overwritten")
}

func TestSetupIPTablesRulesForwardIsolation(t *testing.T) {
	enterIsolatedNetns(t)
	ctx := context.Background()

	m1 := &manager{
		config: &config.Config{
			Network: config.NetworkConfig{
				BridgeName:      "br1",
				SubnetCIDR:      "172.30.0.0/16",
				UplinkInterface: "eth0",
			},
		},
	}

	require.NoError(t, m1.setupIPTablesRules(ctx, "172.30.0.0/16", "br1"))

	assert.True(t, m1.isForwardRuleCorrect("br1", "eth0", "ACCEPT", "hypeman-fwd-out-br1", 1))
	assert.True(t, m1.isForwardRuleCorrect("eth0", "br1", "ACCEPT", "hypeman-fwd-in-br1", 2))
	assert.True(t, m1.isForwardRuleCorrect("br1", "br1", "DROP", "hypeman-fwd-isolate-br1", 3))
	assert.Equal(t, 3, m1.lastHypemanForwardRulePosition())

	// Idempotent re-run keeps the exact rules in place.
	require.NoError(t, m1.setupIPTablesRules(ctx, "172.30.0.0/16", "br1"))
	assert.True(t, m1.isForwardRuleCorrect("br1", "eth0", "ACCEPT", "hypeman-fwd-out-br1", 1))
	assert.True(t, m1.isForwardRuleCorrect("eth0", "br1", "ACCEPT", "hypeman-fwd-in-br1", 2))
	assert.True(t, m1.isForwardRuleCorrect("br1", "br1", "DROP", "hypeman-fwd-isolate-br1", 3))

	// Corrupt ordering, target, and add a duplicate: setupIPTablesRules must recover.
	require.NoError(t, newIPTablesCommand("-I", "FORWARD", "1", "-j", "RETURN").Run())
	require.NoError(t, newIPTablesCommand("-A", "FORWARD", "-i", "br1", "-o", "br1",
		"-m", "comment", "--comment", "hypeman-fwd-isolate-br1", "-j", "ACCEPT").Run())

	require.NoError(t, m1.setupIPTablesRules(ctx, "172.30.0.0/16", "br1"))
	assert.True(t, m1.isForwardRuleCorrect("br1", "eth0", "ACCEPT", "hypeman-fwd-out-br1", 1))
	assert.True(t, m1.isForwardRuleCorrect("eth0", "br1", "ACCEPT", "hypeman-fwd-in-br1", 2))
	assert.True(t, m1.isForwardRuleCorrect("br1", "br1", "DROP", "hypeman-fwd-isolate-br1", 3))

	// ensureDockerForwardJump inserts after all three hypeman rules (position 4).
	require.NoError(t, newIPTablesCommand("-N", "DOCKER-FORWARD").Run())
	require.NoError(t, m1.setupIPTablesRules(ctx, "172.30.0.0/16", "br1"))
	out, err := newIPTablesCommand("-L", "FORWARD", "--line-numbers", "-n", "-v").Output()
	require.NoError(t, err)
	assert.Contains(t, string(out), "\n4 ")
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "4 ") {
			assert.Contains(t, line, "DOCKER-FORWARD")
		}
	}

	// A second manager whose bridge name shares a prefix ("br10" vs "br1") must not
	// clobber br1's rules, and deleting br1's rule must leave br10's intact.
	m10 := &manager{
		config: &config.Config{
			Network: config.NetworkConfig{
				BridgeName:      "br10",
				SubnetCIDR:      "172.31.0.0/16",
				UplinkInterface: "eth0",
			},
		},
	}
	require.NoError(t, m10.setupIPTablesRules(ctx, "172.31.0.0/16", "br10"))
	assert.True(t, m10.isForwardRuleCorrect("br10", "br10", "DROP", "hypeman-fwd-isolate-br10", 3))

	outAfterSecond, err := newIPTablesCommand("-S", "FORWARD").Output()
	require.NoError(t, err)
	assert.Contains(t, string(outAfterSecond), "--comment hypeman-fwd-isolate-br1 -j DROP", "br1 isolation rule should still be present")
	assert.Contains(t, string(outAfterSecond), "--comment hypeman-fwd-isolate-br10 -j DROP", "br10 isolation rule should be present")

	m1.deleteForwardRuleByComment("hypeman-fwd-isolate-br1")
	outAfterDelete, err := newIPTablesCommand("-S", "FORWARD").Output()
	require.NoError(t, err)
	assert.NotContains(t, string(outAfterDelete), "--comment hypeman-fwd-isolate-br1 -j DROP")
	assert.Contains(t, string(outAfterDelete), "--comment hypeman-fwd-isolate-br10 -j DROP")
}
