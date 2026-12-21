package daemon

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aryanmehrotra/sbx/internal/fc"
)

// A docker sandbox's hosted filter refuses what its microVM sibling refuses: an allowed name
// that resolves into a private range, CGNAT, another sandbox's bridge or this host is dialled by
// the daemon, so no sandbox policy may open it. Measured on v0.18.0 before this: an allowed
// *.sslip.io name for the VM's own 172.31.0.123 was dialled and answered.
func TestADockerSandboxFilterRefusesPrivateAndHostAddresses(t *testing.T) {
	refuse := hostedRefuse("", nil)

	for _, a := range []string{
		"10.0.0.5", "172.31.0.123", "172.17.0.1", "192.168.1.1", "100.64.0.1",
		"198.18.144.1", "198.19.3.1", "127.0.0.1", "169.254.169.254", "fd00::1", "::1",
	} {
		if !refuse(netip.MustParseAddr(a)) {
			t.Errorf("%s: dialled, want refused", a)
		}
	}

	for _, a := range []string{"1.1.1.1", "93.184.215.14", "2606:4700:4700::1111"} {
		if refuse(netip.MustParseAddr(a)) {
			t.Errorf("%s: refused, want dialled (a public address)", a)
		}
	}
}

// The operator, and only the operator, widens it: --vm-egress-allow opens a private range to
// every filter this daemon hosts, docker's included, but never the host itself.
func TestTheOperatorWidensADockerFilterButNeverOpensTheHost(t *testing.T) {
	refuse := hostedRefuse("", []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")})

	if refuse(netip.MustParseAddr("10.20.1.5")) {
		t.Error("10.20.1.5 is inside --vm-egress-allow and was refused")
	}

	if !refuse(netip.MustParseAddr("10.21.1.5")) {
		t.Error("10.21.1.5 is outside --vm-egress-allow and was dialled")
	}

	if !refuse(netip.MustParseAddr("127.0.0.1")) {
		t.Error("loopback must stay refused whatever the operator widens")
	}
}

// A microVM's filter keeps its own plan.
func TestAMicroVMFilterStillRefusesItsPlan(t *testing.T) {
	if !hostedRefuse("sbxfc3", nil)(netip.MustParseAddr("10.231.3.1")) {
		t.Error("a microVM filter must refuse its own plan")
	}
}

// A guard that failed to install is tried again: wanted and absent installs, wanted and present
// checks, and both wait out the same throttle. Before this the install ran once at filter start.
func TestGuardDecisionRetriesAMissingGuardOnTheCheckThrottle(t *testing.T) {
	now := time.Now()
	recent, old := now.Add(-time.Second), now.Add(-egressGuardCheckEvery)

	for _, c := range []struct {
		name         string
		wanted, have bool
		checked      time.Time
		want         guardAction
	}{
		{"not wanted", false, false, old, guardNone},
		{"missing, due: retried", true, false, old, guardInstall},
		{"missing, never tried", true, false, time.Time{}, guardInstall},
		{"missing, tried just now", true, false, recent, guardNone},
		{"present, due: checked", true, true, old, guardEnsure},
		{"present, checked just now", true, true, recent, guardNone},
	} {
		if got := guardDecision(c.wanted, c.have, c.checked, now); got != c.want {
			t.Errorf("%s: guardDecision = %d, want %d", c.name, got, c.want)
		}
	}
}

// ipt is an iptables that records its commands and answers -S from a script.
type ipt struct {
	mu   sync.Mutex
	cmds []string
	s    map[string]string // "" or "mangle" -> -S output
	fail string
}

func (i *ipt) run(_ context.Context, args ...string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	cmd := strings.Join(args, " ")
	i.cmds = append(i.cmds, cmd)

	if i.fail != "" && strings.HasPrefix(cmd, i.fail) {
		return "", errors.New("iptables: failed")
	}

	// Nothing is installed yet: every -C (a hook, a chain's DROP) reports the rule missing.
	if slices.Contains(args, "-C") {
		return "", errors.New("iptables: Bad rule (does a matching rule exist in that chain?)")
	}

	if args[len(args)-1] == "-S" {
		if args[0] == "-t" {
			return i.s[args[1]], nil
		}

		return i.s[""], nil
	}

	return "", nil
}

func testGuard(i *ipt, ifaces map[string]string) *fc.Guard {
	return &fc.Guard{Port: 20999, Run: i.run, ProcSys: "/nonexistent/sbx-test", Sysctl: func(string, string) error { return nil },
		Iface: func(gw string) (string, error) {
			if n, ok := ifaces[gw]; ok {
				return n, nil
			}

			return "", errors.New("no interface holds " + gw)
		}}
}

// A chain whose bridge is gone is released, hooks included; a chain whose bridge is up, and one
// that is not sbx's, are left alone.
func TestTheStartupSweepRemovesOnlyChainsOfBridgesThatAreGone(t *testing.T) {
	i := &ipt{s: map[string]string{
		"": "-N SBX-EG198-18-1-1\n-N SBX-EG198-18-2-1\n-N SBX-FC5\n" +
			"-A INPUT -i br-gone -j SBX-EG198-18-1-1\n-A INPUT -i br-up -j SBX-EG198-18-2-1\n",
		"mangle": "-N SBX-EG198-18-1-1\n-N SBX-EG198-18-2-1\n-A PREROUTING -i br-gone -j SBX-EG198-18-1-1\n",
	}}
	d := &daemon{egressGuard: testGuard(i, map[string]string{"198.18.2.1": "br-up"})}

	d.sweepOrphanEgressGuards()

	all := strings.Join(i.cmds, "\n")

	for _, want := range []string{
		"-D INPUT -i br-gone -j SBX-EG198-18-1-1",
		"-t mangle -D PREROUTING -i br-gone -j SBX-EG198-18-1-1",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}

	for _, c := range i.cmds {
		if strings.Contains(c, "SBX-EG198-18-2-1") && !strings.HasSuffix(c, "-S") {
			t.Errorf("a live bridge's chain was touched: %q", c)
		}

		if strings.Contains(c, "SBX-FC5") {
			t.Errorf("a microVM chain was touched: %q", c)
		}
	}
}

// A bridge docker recreated under a new interface name is guarded on the new one, and the old
// name's rules are released: Ensure on a stale name would check an interface that is gone.
func TestEnsureFollowsTheGatewayToItsNewInterface(t *testing.T) {
	i := &ipt{}
	d := &daemon{egressGuard: testGuard(i, map[string]string{"198.18.9.1": "br-new"})}

	got := d.ensureEgressGuard("sb", fc.EgressBridge{Iface: "br-old", GW: "198.18.9.1"})
	if got.Bridge() != "br-new" {
		t.Fatalf("guarded bridge = %q, want br-new", got.Bridge())
	}

	all := strings.Join(i.cmds, "\n")
	if !strings.Contains(all, "-D INPUT -i br-old -j SBX-EG198-18-9-1") {
		t.Errorf("the old interface's hook was not released:\n%s", all)
	}

	if !strings.Contains(all, "-I INPUT 1 -i br-new -j SBX-EG198-18-9-1") {
		t.Errorf("the new interface was not hooked:\n%s", all)
	}
}

// A gateway outside sbx's block is another network's: no rule is written for it.
func TestInstallEgressGuardRefusesAGatewayOutsideSbxsBlock(t *testing.T) {
	i := &ipt{}
	d := &daemon{egressGuard: testGuard(i, map[string]string{"172.17.0.1": "docker0", "fd00::1": "br-6"})}

	for _, gw := range []string{"172.17.0.1", "fd00::1"} {
		if _, ok := d.installEgressGuard("sb", gw); ok {
			t.Errorf("a guard was installed for %s", gw)
		}
	}

	if len(i.cmds) != 0 {
		t.Errorf("iptables was run for a refused gateway: %q", i.cmds)
	}

	if _, ok := d.installEgressGuard("sb", "198.18.4.1"); ok {
		t.Error("no interface holds 198.18.4.1, yet a guard was reported")
	}
}
