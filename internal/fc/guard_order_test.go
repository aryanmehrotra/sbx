package fc

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// Every rule being there is not enough: an interrupted rewrite leaves old rules below the new
// ones, or a DROP above the rules that let traffic by.
func TestEnsureRewritesAChainOfTheWrongCountOrOrder(t *testing.T) {
	ctx := context.Background()

	for name, broken := range map[string][]string{
		"old rules left below": slices.Concat(guarded, guarded[1:]),
		"DROP above the rest":  {guarded[2], guarded[0], guarded[1]},
	} {
		f := newFakeTables()
		g := f.guard()
		a := Addr{Slot: 5}

		if err := g.Install(ctx, a); err != nil {
			t.Fatal(err)
		}

		f.chains["SBX-FC5"] = slices.Clone(broken)

		if repaired, err := g.Ensure(ctx, a); err != nil || !repaired {
			t.Fatalf("%s: Ensure = %v, %v, want a repair", name, repaired, err)
		}

		if got := f.chains["SBX-FC5"]; !slices.Equal(got, guarded) {
			t.Fatalf("%s: chain = %q, want %q", name, got, guarded)
		}

		f.cmds = nil

		if repaired, err := g.Ensure(ctx, a); err != nil || repaired || len(writes(f.cmds)) != 0 {
			t.Fatalf("%s: second Ensure = %v, %v, wrote %q", name, repaired, err, writes(f.cmds))
		}
	}
}

// A docker bridge's whole chain, as iptables prints it, is whole; and a check by a service with
// no filter, on a bridge that has the filter's door, repairs nothing.
func TestAWholeBridgeChainIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	f := newFakeTables()
	g := f.guard()
	open := EgressBridge{Iface: "br-1", GW: "198.18.7.1"}
	shut := open
	shut.NoDoor = true

	for _, b := range []EgressBridge{open, shut} {
		f.chains = newFakeTables().chains

		if err := g.Install(ctx, b); err != nil {
			t.Fatal(err)
		}

		for _, check := range []EgressBridge{b, shut} {
			f.cmds = nil

			if repaired, err := g.Ensure(ctx, check); err != nil || repaired || len(writes(f.cmds)) != 0 {
				t.Fatalf("installed %+v, Ensure(%+v) = %v, %v, wrote %q", b, check, repaired, err, writes(f.cmds))
			}
		}
	}
}

func TestRuleKeyReadsWhatIptablesPrints(t *testing.T) {
	for written, printed := range map[string]string{
		"-p tcp -d 198.18.7.1 --dport 20999 -j RETURN":         "-d 198.18.7.1/32 -p tcp -m tcp --dport 20999 -j RETURN",
		"! -s 198.18.7.0/24 -j DROP":                           "! -s 198.18.7.0/24 -j DROP",
		"-m conntrack --ctstate ESTABLISHED,RELATED -j RETURN": "-m conntrack --ctstate RELATED,ESTABLISHED -j RETURN",
	} {
		if a, b := ruleKey(strings.Fields(written)), ruleKey(strings.Fields(printed)); a != b {
			t.Errorf("%q and %q differ: %q, %q", written, printed, a, b)
		}
	}

	if ruleKey(strings.Fields("! -s 198.18.7.0/24 -j DROP")) == ruleKey(strings.Fields("-s 198.18.7.0/24 -j DROP")) {
		t.Error("a negated match reads as the match itself")
	}
}

// A bridge just made inherits no door from a chain an older bridge of its /24 left, hooked to an
// interface that is gone.
func TestAFreshBridgeInheritsNoDoorFromAStaleChain(t *testing.T) {
	ctx := context.Background()
	f := newFakeTables()
	g := f.guard()
	old := EgressBridge{Iface: "br-old", GW: "198.18.7.1"}

	if err := g.Install(ctx, old); err != nil {
		t.Fatal(err)
	}

	if err := g.Install(ctx, EgressBridge{Iface: "br-new", GW: old.GW, NoDoor: true, Fresh: true}); err != nil {
		t.Fatal(err)
	}

	for _, chain := range []string{old.Chain(), "mangle/" + old.Chain()} {
		if slices.ContainsFunc(f.chains[chain], func(r string) bool { return strings.Contains(r, "--dport") }) {
			t.Errorf("%s kept the old filter's port: %q", chain, f.chains[chain])
		}
	}

	if !slices.Contains(f.chains["INPUT"], "-i br-new -j "+old.Chain()) {
		t.Errorf("br-new was not hooked: %q", f.chains["INPUT"])
	}
}
