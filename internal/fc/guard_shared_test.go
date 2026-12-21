package fc

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
)

// A chain is named by the gateway only, and hooks are removed by interface. A sandbox recreated on
// the same /24 under a new bridge has hooks to the same chain, so releasing the old bridge must
// not flush it: an empty chain RETURNs everything, and the host is open to the new bridge.
func TestReleaseNeverFlushesAChainAnotherBridgeStillJumpsTo(t *testing.T) {
	f := newFakeTables()
	g := f.guard()
	ctx := context.Background()

	oldB := EgressBridge{Iface: "br-old", GW: "198.18.9.1"}
	newB := EgressBridge{Iface: "br-new", GW: "198.18.9.1"}
	chain := oldB.Chain()

	for _, b := range []EgressBridge{oldB, newB} {
		if err := g.Install(ctx, b); err != nil {
			t.Fatal(err)
		}
	}

	whole := slices.Clone(f.chains[chain])
	mangle := slices.Clone(f.chains["mangle/"+chain])

	if len(whole) == 0 || len(mangle) == 0 {
		t.Fatalf("setup: chains are empty: %v", f.chains)
	}

	cmdsBefore := len(f.cmds)

	if err := g.Release(ctx, oldB); err != nil {
		t.Fatal(err)
	}

	for _, c := range f.cmds[cmdsBefore:] {
		if strings.HasPrefix(c, "-F "+chain) || strings.HasPrefix(c, "-X "+chain) ||
			strings.HasPrefix(c, "-t mangle -F "+chain) || strings.HasPrefix(c, "-t mangle -X "+chain) {
			t.Fatalf("release of br-old touched a chain br-new uses: %q", c)
		}
	}

	if !slices.Equal(f.chains[chain], whole) || !slices.Equal(f.chains["mangle/"+chain], mangle) {
		t.Fatalf("the chain was emptied: filter %q, mangle %q", f.chains[chain], f.chains["mangle/"+chain])
	}

	if !slices.Contains(f.chains["INPUT"], "-i br-new -j "+chain) ||
		!slices.Contains(f.chains["mangle/PREROUTING"], "-i br-new -j "+chain) {
		t.Fatalf("br-new lost its hooks: INPUT %q, PREROUTING %q", f.chains["INPUT"], f.chains["mangle/PREROUTING"])
	}

	if slices.Contains(f.chains["INPUT"], "-i br-old -j "+chain) {
		t.Fatalf("br-old's own hook stayed: %q", f.chains["INPUT"])
	}

	// The last bridge to go takes the chain with it.
	if err := g.Release(ctx, newB); err != nil {
		t.Fatal(err)
	}

	if _, ok := f.chains[chain]; ok {
		t.Fatal("the filter chain outlived its last bridge")
	}

	if _, ok := f.chains["mangle/"+chain]; ok {
		t.Fatal("the mangle chain outlived its last bridge")
	}

	if got := f.chains["INPUT"]; len(got) != 2 {
		t.Fatalf("INPUT = %q, want only the host's own two rules", got)
	}
}

// A listing that cannot be read is not "no references": the chain stays and the error is reported.
func TestReleaseKeepsAChainWhenItsReferencesCannotBeRead(t *testing.T) {
	f := newFakeTables()
	g := f.guard()
	ctx := context.Background()
	b := EgressBridge{Iface: "br-a", GW: "198.18.9.1"}

	if err := g.Install(ctx, b); err != nil {
		t.Fatal(err)
	}

	f.fail = "-S"

	if err := g.Release(ctx, b); err == nil {
		t.Fatal("a release that could not look for references reported success")
	}

	if len(f.chains[b.Chain()]) == 0 {
		t.Fatal("the chain was flushed without knowing whether it was in use")
	}
}

// Every guard operation is taken under the cross-process lock, and the lock is let go after it.
func TestGuardOperationsHoldTheCrossProcessLock(t *testing.T) {
	f := newFakeTables()
	g := f.guard()

	var mu sync.Mutex

	var held, taken, released int

	g.Lock = func(context.Context) (func(), error) {
		mu.Lock()
		defer mu.Unlock()

		held++
		taken++

		return func() { mu.Lock(); held--; released++; mu.Unlock() }, nil
	}

	inner := g.Run
	g.Run = func(ctx context.Context, args ...string) (string, error) {
		mu.Lock()
		h := held
		mu.Unlock()

		if h != 1 {
			t.Errorf("iptables %q ran with the lock held %d times, want 1", args, h)
		}

		return inner(ctx, args...)
	}

	ctx := context.Background()
	b := EgressBridge{Iface: "br-a", GW: "198.18.9.1"}

	steps := map[string]func() error{
		"Install": func() error { return g.Install(ctx, b) },
		"Ensure":  func() error { _, err := g.Ensure(ctx, b); return err },
		"Sweep": func() error {
			_, err := g.SweepEgress(ctx, netip.MustParsePrefix("198.18.0.0/15"), func(string) bool { return true })
			return err
		},
		"Release": func() error { return g.Release(ctx, b) },
	}

	for _, name := range []string{"Install", "Ensure", "Sweep", "Release"} {
		before := taken

		if err := steps[name](); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if taken != before+1 || held != 0 {
			t.Fatalf("%s took the lock %d times and left it held %d", name, taken-before, held)
		}
	}

	if taken != released {
		t.Fatalf("lock taken %d times, released %d", taken, released)
	}
}

// A lock that cannot be taken stops the change: nothing is written without it.
func TestGuardWritesNothingWhenTheLockCannotBeTaken(t *testing.T) {
	f := newFakeTables()
	g := f.guard()
	g.Lock = func(context.Context) (func(), error) { return nil, errors.New("lock busy") }

	if err := g.Install(context.Background(), EgressBridge{Iface: "br-a", GW: "198.18.9.1"}); err == nil {
		t.Fatal("Install without the lock reported success")
	}

	if len(f.cmds) != 0 {
		t.Fatalf("iptables ran without the lock: %q", f.cmds)
	}
}

// Only chains of sbx's own block are swept: SBX-EG10-0-0-1 decodes to a gateway nobody holds, but
// sbx never made a bridge there.
func TestSweepLeavesChainsOutsideSbxsBlock(t *testing.T) {
	f := newFakeTables()
	f.chains["SBX-EG10-0-0-1"] = []string{"-j DROP"}
	f.chains["SBX-EG198-18-1-1"] = []string{"-j DROP"}
	f.chains["INPUT"] = append(f.chains["INPUT"], "-i br-x -j SBX-EG10-0-0-1")

	removed, err := f.guard().SweepEgress(context.Background(), netip.MustParsePrefix("198.18.0.0/15"),
		func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(removed, []string{"198.18.1.1"}) {
		t.Fatalf("removed %q, want only 198.18.1.1", removed)
	}

	if _, ok := f.chains["SBX-EG10-0-0-1"]; !ok {
		t.Fatal("a chain outside sbx's block was removed")
	}

	if !slices.Contains(f.chains["INPUT"], "-i br-x -j SBX-EG10-0-0-1") {
		t.Fatal("a hook outside sbx's block was removed")
	}
}
