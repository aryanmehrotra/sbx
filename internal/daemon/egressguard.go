package daemon

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"time"

	"github.com/aryanmehrotra/sbx/internal/egress"
	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/logs"
	"github.com/aryanmehrotra/sbx/internal/provider"
)

// egressGuardCheckEvery is how often a hosted docker filter's host guard is re-checked (`-C` only,
// no write while it is whole). Discovery ticks far more often than a firewall is reloaded, and a
// check is a handful of iptables processes, so it is throttled rather than run every tick.
const egressGuardCheckEvery = 30 * time.Second

// egressGuardTimeout bounds one install, check or release: iptables waits for the xtables lock
// (-w), and a host whose lock is held for minutes must not hold up the next discovery pass.
const egressGuardTimeout = 20 * time.Second

// guardForEgress is the Guard for the docker egress bridges whose filters this daemon hosts, or
// nil when the operator closes the host themselves (SBX_FC_FIREWALL=unmanaged, the same switch as
// the microVM bridges: one statement of who owns the host firewall, not two).
func (d *daemon) guardForEgress() *fc.Guard {
	d.egressGuardOnce.Do(func() {
		if d.egressGuard != nil {
			return // set by a test
		}

		mode, err := fc.FirewallFromEnv(os.Getenv)
		if err != nil || mode == fc.FirewallUnmanaged {
			return
		}

		port := d.egressPort
		if port == 0 {
			port = provider.EgressProxyPort
		}

		d.egressGuard = fc.NewGuard(port)
	})

	return d.egressGuard
}

// installEgressGuard closes this host to the guests of the docker bridge whose gateway is gw,
// except for the filter's port. It reports the bridge it guarded, or false when it guarded none.
//
// A failure is logged as a warning and not a refusal: the sandbox is already running when its
// filter is reconciled, and refusing here would stop no packet. The caller that needs the
// guard (ZopDay's agent runner) checks for the chain before it starts work.
func (d *daemon) installEgressGuard(sandbox, gw string) (fc.Bridge, bool) {
	// A loopback gateway is no bridge: a filter bound there (a test's) has no guests to close the
	// host to, and guarding lo would cut the host off from itself.
	if a, err := netip.ParseAddr(gw); err == nil && a.IsLoopback() {
		return nil, false
	}

	g := d.guardForEgress()
	if g == nil {
		return nil, false
	}

	iface, err := fc.IfaceFor(gw)
	if err != nil {
		logs.Default.Warn(sandbox, "", "egress guard: %v; the host is open to this sandbox's guests", err)
		return nil, false
	}

	b := fc.EgressBridge{Iface: iface, GW: gw}

	ctx, cancel := context.WithTimeout(context.Background(), egressGuardTimeout)
	defer cancel()

	if err := g.Install(ctx, b); err != nil {
		if errors.Is(err, fc.ErrNoFirewall) {
			logs.Default.Warn(sandbox, "", "egress guard: iptables is not on PATH, so this host's own "+
				"addresses stay reachable from the sandbox. Install iptables, or close INPUT from %s yourself "+
				"and set SBX_FC_FIREWALL=unmanaged", iface)

			return nil, false
		}

		logs.Default.Warn(sandbox, "", "egress guard on %s: %v. Check `iptables -S %s` and "+
			"`iptables -t mangle -S %s`; the host is open to this sandbox's guests until it is installed",
			iface, err, b.Chain(), b.Chain())

		return nil, false
	}

	logs.Default.Info(sandbox, "", "egress guard on %s: host closed except %s:%d", iface, gw, g.Port)

	return b, true
}

// ensureEgressGuard puts back a guard a firewall reload or a hand flush removed.
func (d *daemon) ensureEgressGuard(sandbox string, b fc.Bridge) {
	g := d.guardForEgress()
	if g == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), egressGuardTimeout)
	defer cancel()

	repaired, err := g.Ensure(ctx, b)

	switch {
	case err != nil:
		logs.Default.Warn(sandbox, "", "egress guard on %s could not be checked or repaired: %v", b.Bridge(), err)
	case repaired:
		logs.Default.Warn(sandbox, "", "egress guard on %s was missing a rule and has been put back", b.Bridge())
	}
}

// releaseEgressGuard removes the bridge's rules with its filter, so a host with no filtered
// docker sandbox carries no rule of sbx's.
func (d *daemon) releaseEgressGuard(sandbox string, b fc.Bridge) {
	g := d.guardForEgress()
	if g == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), egressGuardTimeout)
	defer cancel()

	if err := g.Release(ctx, b); err != nil {
		logs.Default.Warn(sandbox, "", "egress guard on %s could not be removed: %v", b.Bridge(), err)
	}
}

// hostedRefuse is the Refuse of a filter this daemon hosts: a microVM's (bridge set) refuses its
// own plan, a docker sandbox's refuses sbx's egress block, and both refuse private ranges and every
// subnet this host is on unless the operator widens them (--vm-egress-allow). Any filter hosted
// here dials as this daemon, so the sandbox's policy, written by its API caller, opens none of it.
func hostedRefuse(bridge string, widen []netip.Prefix) func(netip.Addr) bool {
	if bridge != "" {
		return egress.VMRefuse(fc.Plan, widen)
	}

	return egress.VMRefuse(provider.EgressBlock, widen)
}
