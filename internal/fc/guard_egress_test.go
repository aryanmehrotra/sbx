package fc

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A docker egress bridge gets the same two chains as a microVM's, and no FORWARD drop: docker
// forwards an inbound published port INTO the bridge, and what a guest starts is already dropped
// in mangle PREROUTING before it can be routed or DNATed.
func TestADockerEgressBridgeIsClosedToTheHostButKeepsForward(t *testing.T) {
	f := newFakeTables()
	g := &Guard{Port: 20999, Run: f.run}
	b := EgressBridge{Iface: "br-e394f7c406dd", GW: "198.18.144.1"}

	if err := g.Install(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	chain := "SBX-EG198-18-144-1"
	if b.Chain() != chain {
		t.Fatalf("chain = %q, want %q", b.Chain(), chain)
	}

	want := []string{
		"! -s 198.18.144.0/24 -j DROP",
		"-m conntrack --ctstate ESTABLISHED,RELATED -j RETURN",
		"-p tcp -d 198.18.144.1 --dport 20999 -j RETURN",
		"-d 198.18.144.1 -j DROP",
		"-d 198.18.144.0/24 -j RETURN",
		"-j DROP",
	}
	if got := f.chains["mangle/"+chain]; !slices.Equal(got, want) {
		t.Fatalf("mangle chain = %q, want %q", got, want)
	}

	if !slices.Contains(f.chains["mangle/PREROUTING"], "-i br-e394f7c406dd -j "+chain) {
		t.Fatalf("PREROUTING does not send the bridge to its chain: %q", f.chains["mangle/PREROUTING"])
	}

	if !slices.Contains(f.chains["INPUT"], "-i br-e394f7c406dd -j "+chain) {
		t.Fatalf("INPUT does not send the bridge to its chain: %q", f.chains["INPUT"])
	}

	if fwd := f.chains["mangle/FORWARD"]; len(fwd) != 0 {
		t.Fatalf("a docker egress bridge must keep FORWARD, got %q", fwd)
	}

	whole, err := g.tablesWhole(context.Background(), b)
	if err != nil || !whole {
		t.Fatalf("tablesWhole = %v, %v; want true", whole, err)
	}

	if err := g.Release(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	if _, ok := f.chains[chain]; ok {
		t.Fatal("filter chain survived Release")
	}

	if _, ok := f.chains["mangle/"+chain]; ok {
		t.Fatal("mangle chain survived Release")
	}

	if slices.Contains(f.chains["INPUT"], "-i br-e394f7c406dd -j "+chain) {
		t.Fatal("INPUT hook survived Release")
	}
}

// A microVM bridge keeps both FORWARD drops: generalising the guard must not have dropped them.
func TestAMicroVMBridgeStillGetsTheForwardDrops(t *testing.T) {
	f := newFakeTables()
	g := &Guard{Port: 20999, Run: f.run}

	if err := g.Install(context.Background(), Addr{Slot: 5}); err != nil {
		t.Fatal(err)
	}

	fwd := f.chains["mangle/FORWARD"]
	if !slices.Contains(fwd, "-o sbxfc5 -j DROP") || !slices.Contains(fwd, "-i sbxfc5 -j DROP") {
		t.Fatalf("mangle FORWARD = %q, want both drops", fwd)
	}
}

func TestEgressBridgeChainNamesFitIptables(t *testing.T) {
	for _, gw := range []string{"198.18.0.1", "198.19.255.255", "198.18.144.1"} {
		if n := (EgressBridge{GW: gw}).Chain(); len(n) > 28 || n == "" {
			t.Fatalf("chain %q for %s is not a usable iptables chain name", n, gw)
		}
	}

	// A gateway that is not IPv4 has no name, and Install refuses it rather than inventing one.
	for _, gw := range []string{"fd00::1", "", "not-an-ip"} {
		if n := (EgressBridge{GW: gw}).Chain(); n != "" {
			t.Fatalf("chain %q for %q, want none", n, gw)
		}

		f := newFakeTables()
		if err := f.guard().Install(context.Background(), EgressBridge{Iface: "br-1", GW: gw}); err == nil {
			t.Fatalf("Install accepted gateway %q", gw)
		}

		if len(f.cmds) != 0 {
			t.Fatalf("a refused gateway %q still ran %q", gw, f.cmds)
		}
	}
}

// Two bridges in the two /16s of sbx's block with the same last three octets used to share a chain
// (the name dropped the first octet), so the second install reused or rewrote the first's.
func TestEgressBridgesInDifferentSixteensGetDifferentChains(t *testing.T) {
	a := EgressBridge{Iface: "br-a", GW: "198.18.5.1"}
	b := EgressBridge{Iface: "br-b", GW: "198.19.5.1"}

	if a.Chain() == b.Chain() {
		t.Fatalf("both bridges map to %s", a.Chain())
	}

	f := newFakeTables()
	g := f.guard()

	for _, br := range []EgressBridge{a, b} {
		if err := g.Install(context.Background(), br); err != nil {
			t.Fatal(err)
		}
	}

	for _, br := range []EgressBridge{a, b} {
		if whole, err := g.tablesWhole(context.Background(), br); err != nil || !whole {
			t.Fatalf("%s: tablesWhole = %v, %v", br.GW, whole, err)
		}
	}
}

// A chain of the right name that is not whole and names another gateway is not rewritten: its
// rules belong to some other bridge, and flushing them would open that one.
func TestInstallDoesNotFlushAChainThatNamesAnotherGateway(t *testing.T) {
	f := newFakeTables()
	b := EgressBridge{Iface: "br-1", GW: "198.18.5.1"}
	chain := b.Chain()

	foreign := []string{"-p tcp -d 198.19.9.1 --dport 20999 -j RETURN", "-j DROP"}
	f.chains["mangle/"+chain] = slices.Clone(foreign)

	err := f.guard().Install(context.Background(), b)
	if err == nil || !strings.Contains(err.Error(), "198.19.9.1") {
		t.Fatalf("Install = %v, want a refusal naming 198.19.9.1", err)
	}

	if got := f.chains["mangle/"+chain]; !slices.Equal(got, foreign) {
		t.Fatalf("the other bridge's chain was changed to %q", got)
	}

	if _, ok := f.chains[chain]; ok {
		t.Fatal("a refused install still made the filter chain")
	}

	// The same name with this gateway's own stale contents is rebuilt, as before.
	f.chains["mangle/"+chain] = []string{"-j ACCEPT"}
	if err := f.guard().Install(context.Background(), b); err != nil {
		t.Fatalf("stale chain of its own gateway: %v", err)
	}
}

// With br_netfilter a service-to-service frame of one sandbox traverses mangle PREROUTING on the
// bridge. Its own subnet returns; the gateway, which is the host, is still dropped first. A
// microVM's chain is byte-for-byte what it was.
func TestEgressBridgeChainLetsPeersThroughButNotTheGateway(t *testing.T) {
	f := newFakeTables()
	g := f.guard()
	b := EgressBridge{Iface: "br-1", GW: "198.18.5.1"}

	if err := g.Install(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	rules := f.chains["mangle/"+b.Chain()]
	gwDrop := slices.Index(rules, "-d 198.18.5.1 -j DROP")
	peers := slices.Index(rules, "-d 198.18.5.0/24 -j RETURN")
	last := slices.Index(rules, "-j DROP")

	if gwDrop < 0 || peers < 0 || !(gwDrop < peers && peers < last) {
		t.Fatalf("rules %q: want gateway drop, then peers return, then the final DROP", rules)
	}

	if got := f.chains[b.Chain()]; slices.ContainsFunc(got, func(r string) bool { return strings.Contains(r, "/24") }) {
		t.Fatalf("the filter table has no use for the peers rule: %q", got)
	}

	vm := newFakeTables()
	if err := vm.guard().Install(context.Background(), Addr{Slot: 5}); err != nil {
		t.Fatal(err)
	}

	for _, r := range vm.chains["mangle/SBX-FC5"] {
		if strings.Contains(r, "/24") {
			t.Fatalf("a microVM chain gained a peers rule: %q", r)
		}
	}
}

func TestEgressBridgeForRefusesWhatIsNotSbxs(t *testing.T) {
	block := netip.MustParsePrefix("198.18.0.0/15")
	g := &Guard{Iface: func(gw string) (string, error) { return "br-x", nil }}

	if b, err := g.EgressBridgeFor("198.19.3.1", block); err != nil || b.Iface != "br-x" || b.GW != "198.19.3.1" {
		t.Fatalf("EgressBridgeFor = %+v, %v", b, err)
	}

	for _, gw := range []string{"172.17.0.1", "fd00::1", "garbage", "198.20.0.1"} {
		if _, err := g.EgressBridgeFor(gw, block); err == nil {
			t.Errorf("%q was accepted", gw)
		}
	}
}

func TestParseEgressChainsFindsTheBridgeAndSkipsStrangers(t *testing.T) {
	out := strings.Join([]string{
		"-P INPUT ACCEPT",
		"-N SBX-EG198-18-144-1",
		"-N SBX-FC5",
		"-N SBX-EG1-2-3",
		"-N DOCKER",
		"-A INPUT -i br-e394 -j SBX-EG198-18-144-1",
		"-A INPUT -i sbxfc5 -j SBX-FC5",
		"-A SBX-EG198-18-144-1 -j DROP",
		"-N SBX-EG198-19-9-1",
	}, "\n")

	got := ParseEgressChains(out)
	want := []OrphanChain{{GW: "198.18.144.1", Ifaces: []string{"br-e394"}}, {GW: "198.19.9.1"}}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseEgressChains = %+v, want %+v", got, want)
	}
}

func TestEgressChainsReadsBothTablesAndRoundTripsRelease(t *testing.T) {
	f := newFakeTables()
	g := f.guard()
	b := EgressBridge{Iface: "br-gone", GW: "198.18.77.1"}

	if err := g.Install(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	chains, err := g.EgressChains(context.Background())
	if err != nil || !reflect.DeepEqual(chains, []OrphanChain{{GW: "198.18.77.1", Ifaces: []string{"br-gone"}}}) {
		t.Fatalf("EgressChains = %+v, %v", chains, err)
	}

	if err := g.Release(context.Background(), EgressBridge{Iface: chains[0].Ifaces[0], GW: chains[0].GW}); err != nil {
		t.Fatal(err)
	}

	if chains, _ := g.EgressChains(context.Background()); len(chains) != 0 {
		t.Fatalf("chains left after Release: %+v", chains)
	}
}

// IPv6 from a guest to the host is not an iptables matter here, so a docker egress bridge has it
// turned off too, and Ensure turns it off again after a sysctl reload.
func TestEnsureClosesADockerBridgesIPv6(t *testing.T) {
	f := newFakeTables()
	sys := t.TempDir()
	file := filepath.Join(sys, "net", "ipv6", "conf", "br-1", "disable_ipv6")

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}

	set := func(v string) {
		if err := os.WriteFile(file, []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	set("0")

	writes := 0
	g := &Guard{Port: 20999, Run: f.run, ProcSys: sys, Sysctl: func(_, v string) error { writes++; set(v); return nil }}
	b := EgressBridge{Iface: "br-1", GW: "198.18.7.1"}

	if err := g.Install(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	if repaired, err := g.Ensure(context.Background(), b); err != nil || !repaired || writes != 1 {
		t.Fatalf("Ensure = %v, %v after %d writes; want IPv6 turned off once", repaired, err, writes)
	}

	if repaired, err := g.Ensure(context.Background(), b); err != nil || repaired || writes != 1 {
		t.Fatalf("second Ensure = %v, %v after %d writes; want nothing to do", repaired, err, writes)
	}

	// One that will not turn off is an error, and the iptables half is repaired all the same.
	set("0")
	g.Sysctl = func(string, string) error { return errors.New("read-only file system") }
	f.chains["mangle/PREROUTING"] = []string{"-j CNI-MARK"}

	if _, err := g.Ensure(context.Background(), b); !errors.Is(err, ErrIPv6On) {
		t.Fatalf("Ensure = %v, want ErrIPv6On", err)
	}

	if !slices.Contains(f.chains["mangle/PREROUTING"], "-i br-1 -j "+b.Chain()) {
		t.Fatal("the hook was not put back")
	}
}

func TestABridgeWithNoFilterHasNoDoorAndNeverClosesAnothers(t *testing.T) {
	ctx := context.Background()
	open := EgressBridge{Iface: "br-1", GW: "198.18.7.1"}
	shut := open
	shut.NoDoor = true

	hasPort := func(f *fakeTables) bool {
		return slices.ContainsFunc(f.chains[open.Chain()], func(r string) bool { return strings.Contains(r, "--dport") }) ||
			slices.ContainsFunc(f.chains["mangle/"+open.Chain()], func(r string) bool { return strings.Contains(r, "--dport") })
	}

	f := newFakeTables()
	g := f.guard()

	if err := g.Install(ctx, shut); err != nil {
		t.Fatal(err)
	}

	if hasPort(f) || !slices.Contains(f.chains[open.Chain()], "-j DROP") {
		t.Fatalf("a deny bridge's chains: %q", f.chains)
	}

	// A filtered service joins the bridge: the door opens, in a chain that is already hooked,
	// which is never flushed on the way.
	f.cmds = nil

	if err := g.Install(ctx, open); err != nil {
		t.Fatal(err)
	}

	if slices.ContainsFunc(f.cmds, func(c string) bool { return strings.Contains(c, "-F ") }) {
		t.Fatalf("a hooked chain was flushed: %q", f.cmds)
	}

	want := []string{"-m conntrack --ctstate ESTABLISHED,RELATED -j RETURN", "-p tcp -d 198.18.7.1 --dport 20999 -j ACCEPT", "-j DROP"}
	if got := f.chains[open.Chain()]; !slices.Equal(got, want) {
		t.Fatalf("rewritten chain = %q, want %q", got, want)
	}

	// The deny service's own install, and its Ensure, leave that door.
	for range 2 {
		if err := g.Install(ctx, shut); err != nil {
			t.Fatal(err)
		}

		if repaired, err := g.Ensure(ctx, shut); err != nil || repaired {
			t.Fatalf("Ensure(deny) = %v, %v", repaired, err)
		}
	}

	// Nor when the deny service is the one to repair a chain that lost a rule.
	chain := open.Chain()
	f.chains[chain] = slices.DeleteFunc(f.chains[chain], func(r string) bool { return r == "-j DROP" })

	if repaired, err := g.Ensure(ctx, shut); err != nil || !repaired {
		t.Fatalf("Ensure(deny) of a damaged chain = %v, %v", repaired, err)
	}

	if got := f.chains[chain]; !slices.Equal(got, want) {
		t.Fatalf("the deny service's repair left %q, want %q", got, want)
	}
}

// A rule taken out of a chain (not only the final DROP, not only a hook) is put back.
func TestEnsurePutsBackAnySingleRule(t *testing.T) {
	ctx := context.Background()
	f := newFakeTables()
	g := f.guard()
	b := EgressBridge{Iface: "br-1", GW: "198.18.7.1"}

	if err := g.Install(ctx, b); err != nil {
		t.Fatal(err)
	}

	for _, chain := range []string{b.Chain(), "mangle/" + b.Chain()} {
		whole := slices.Clone(f.chains[chain])

		for i := range whole {
			f.chains[chain] = slices.Delete(slices.Clone(whole), i, i+1)

			if repaired, err := g.Ensure(ctx, b); err != nil || !repaired {
				t.Fatalf("%s without %q: Ensure = %v, %v", chain, whole[i], repaired, err)
			}

			if got := f.chains[chain]; !slices.Equal(got, whole) {
				t.Fatalf("%s without %q: rebuilt as %q", chain, whole[i], got)
			}
		}
	}
}

// Docker renames a bridge it makes again on the same subnet: the sweep drops every hook of a gone
// gateway, and only the stale ones of a live one. Not knowing is not gone.
func TestSweepEgressHandlesEveryHookAndKeepsWhatItCannotSee(t *testing.T) {
	ctx := context.Background()
	f := newFakeTables()
	b := EgressBridge{Iface: "br-new", GW: "198.18.7.1"}
	block := netip.MustParsePrefix("198.18.0.0/15")
	resolve := func(string) (string, error) { return "br-new", nil }
	g := f.guard()
	g.Iface = func(gw string) (string, error) { return resolve(gw) }

	if err := g.Install(ctx, b); err != nil {
		t.Fatal(err)
	}

	stale := "-i br-old -j " + b.Chain()
	f.chains["INPUT"] = append(f.chains["INPUT"], stale)
	f.chains["mangle/PREROUTING"] = append(f.chains["mangle/PREROUTING"], stale)

	if removed, err := g.SweepEgress(ctx, block); err != nil || len(removed) != 0 {
		t.Fatalf("sweep of a live bridge = %v, %v", removed, err)
	}

	if slices.Contains(f.chains["INPUT"], stale) || slices.Contains(f.chains["mangle/PREROUTING"], stale) {
		t.Fatal("the hook of the bridge's old name survived")
	}

	if whole, err := g.tablesWhole(ctx, b); err != nil || !whole {
		t.Fatalf("the live guard: %v, %v", whole, err)
	}

	resolve = func(string) (string, error) { return "", errors.New("netlink: interrupted") }

	if removed, err := g.SweepEgress(ctx, block); err == nil || len(removed) != 0 {
		t.Fatalf("sweep that cannot look = %v, %v", removed, err)
	}

	if whole, _ := g.tablesWhole(ctx, b); !whole {
		t.Fatal("a failed lookup released the guard")
	}

	f.chains["INPUT"] = append(f.chains["INPUT"], stale)
	f.chains["mangle/PREROUTING"] = append(f.chains["mangle/PREROUTING"], stale)
	resolve = func(gw string) (string, error) { return "", fmt.Errorf("%w %s", ErrNoInterface, gw) }

	removed, err := g.SweepEgress(ctx, block)
	if err != nil || !slices.Equal(removed, []string{b.GW}) {
		t.Fatalf("sweep of a gone bridge = %v, %v", removed, err)
	}

	if chains, _ := g.EgressChains(ctx); len(chains) != 0 {
		t.Fatalf("left after the sweep: %+v", chains)
	}
}

func TestGuardFindsIptablesOutsidePATH(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "iptables"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	old := sbinDirs
	sbinDirs = []string{dir}

	t.Cleanup(func() { sbinDirs = old })
	t.Setenv("PATH", t.TempDir())

	if bin, err := findIptables(); err != nil || bin != filepath.Join(dir, "iptables") {
		t.Fatalf("findIptables = %q, %v", bin, err)
	}

	sbinDirs = nil

	if err := Available(); !errors.Is(err, ErrNoFirewall) {
		t.Fatalf("Available = %v", err)
	}
}
