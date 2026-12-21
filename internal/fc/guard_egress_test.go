package fc

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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

	chain := "SBX-EG18-144-1"
	if b.Chain() != chain {
		t.Fatalf("chain = %q, want %q", b.Chain(), chain)
	}

	want := []string{
		"-m conntrack --ctstate ESTABLISHED,RELATED -j RETURN",
		"-p tcp -d 198.18.144.1 --dport 20999 -j RETURN",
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
	for _, gw := range []string{"198.18.0.1", "198.19.255.1", "fd00::1"} {
		if n := (EgressBridge{GW: gw}).Chain(); len(n) > 28 || n == "" {
			t.Fatalf("chain %q for %s is not a usable iptables chain name", n, gw)
		}
	}
}

// Ensure on a docker egress bridge whose IPv6 docker left on writes nothing to its sysctl and
// reports no repair: the interface is docker's, and a "put back" every 30 s would be a false alarm.
func TestEnsureLeavesADockerBridgesIPv6Alone(t *testing.T) {
	f := newFakeTables()
	sys := t.TempDir()
	writes := 0
	g := &Guard{Port: 20999, Run: f.run, ProcSys: sys, Sysctl: func(string, string) error { writes++; return nil }}
	b := EgressBridge{Iface: "br-1", GW: "198.18.7.1"}

	if err := os.MkdirAll(filepath.Join(sys, "net", "ipv6", "conf", "br-1"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(sys, "net", "ipv6", "conf", "br-1", "disable_ipv6"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := g.Install(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	repaired, err := g.Ensure(context.Background(), b)
	if err != nil || repaired {
		t.Fatalf("Ensure = %v, %v; want no repair and no error", repaired, err)
	}

	if writes != 0 {
		t.Fatalf("Ensure wrote %d sysctl(s) on a docker bridge", writes)
	}

	if whole, err := g.Whole(context.Background(), b); err != nil || !whole {
		t.Fatalf("Whole = %v, %v; want true", whole, err)
	}

	f.chains["mangle/PREROUTING"] = []string{"-j CNI-MARK"} // a firewall reload

	if repaired, err := g.Ensure(context.Background(), b); err != nil || !repaired {
		t.Fatalf("Ensure after a flush = %v, %v; want a repair", repaired, err)
	}
}
