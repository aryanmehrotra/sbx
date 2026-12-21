package daemon

import (
	"context"
	"errors"
	"fmt"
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
		// `sbx create` installs the same chains from its own process.
		d.egressGuard.Lock = fc.HostLock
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
	b, ok, warn := d.tryInstallEgressGuard(sandbox, gw)
	if warn != "" {
		// A guard that cannot be installed is retried every egressGuardCheckEvery, and a failure
		// that never goes away would otherwise log the same line twice a minute for as long as the
		// sandbox lives. The line is logged when the failure first appears or changes.
		if d.guardWarnChanged(gw, warn) {
			logs.Default.Warn(sandbox, "", "%s", warn)
		}
	} else if ok {
		d.guardWarnChanged(gw, "")
	}

	return b, ok
}

// guardWarnChanged records msg as gw's latest install failure and reports whether it differs from
// the one before it. "" is a success: it clears the record, so a later failure is logged again.
func (d *daemon) guardWarnChanged(gw, msg string) bool {
	d.guardWarnMu.Lock()
	defer d.guardWarnMu.Unlock()

	if msg == "" {
		delete(d.guardWarned, gw)
		return false
	}

	if d.guardWarned[gw] == msg {
		return false
	}

	if d.guardWarned == nil {
		d.guardWarned = map[string]string{}
	}

	d.guardWarned[gw] = msg

	return true
}

// tryInstallEgressGuard is installEgressGuard's body: it returns the warning to log instead of
// logging it.
func (d *daemon) tryInstallEgressGuard(sandbox, gw string) (fc.Bridge, bool, string) {
	// A loopback gateway is no bridge: a filter bound there (a test's) has no guests to close the
	// host to, and guarding lo would cut the host off from itself.
	if a, err := netip.ParseAddr(gw); err == nil && a.IsLoopback() {
		return nil, false, ""
	}

	g := d.guardForEgress()
	if g == nil {
		return nil, false, ""
	}

	b, err := g.EgressBridgeFor(gw, provider.EgressBlock)
	if err != nil {
		return nil, false, fmt.Sprintf("egress guard: %v; the host is open to this sandbox's guests", err)
	}

	iface := b.Iface

	ctx, cancel := context.WithTimeout(context.Background(), egressGuardTimeout)
	defer cancel()

	if err := g.Install(ctx, b); err != nil {
		if errors.Is(err, fc.ErrNoFirewall) {
			return nil, false, fmt.Sprintf("egress guard: iptables is not on PATH, so this host's own "+
				"addresses stay reachable from the sandbox. Install iptables, or close INPUT from %s yourself "+
				"and set SBX_FC_FIREWALL=unmanaged", iface)
		}

		return nil, false, fmt.Sprintf("egress guard on %s: %v. Check `iptables -S %s` and "+
			"`iptables -t mangle -S %s`; the host is open to this sandbox's guests until it is installed",
			iface, err, b.Chain(), b.Chain())
	}

	logs.Default.Info(sandbox, "", "egress guard on %s: host closed except %s:%d", iface, gw, g.Port)

	// The guard is iptables, IPv4 only. A guest's kernel brings up an fe80:: address on its own and
	// needs no route for it, so a host service bound to [::] is answered on the bridge's link-local
	// address while docker leaves IPv6 on. Docker owns the bridge's sysctls, so this says so rather
	// than turning it off. Read only.
	if g.EgressIPv6On(b) {
		logs.Default.Warn(sandbox, "", "egress guard on %s covers IPv4 only: IPv6 is enabled on the bridge, "+
			"so a service the host binds to [::] answers its guests on the link-local address. "+
			"Set net.ipv6.conf.%s.disable_ipv6=1 or bind that service to IPv4", iface, iface)
	}

	return b, true, ""
}

// guardAction is what one reconcile does about a hosted docker filter's host guard.
type guardAction int

const (
	guardNone    guardAction = iota // nothing wanted, or checked recently
	guardInstall                    // wanted and absent: a failed install is tried again
	guardEnsure                     // present: put back what a reload removed
)

// guardDecision is the whole retry policy. A guard that failed to install (iptables lock, a
// momentary error) used to stay absent until the filter was recreated, because the install ran
// once at filter start and Ensure only ran for a guard that had been made. Install and Ensure now
// share one throttle, so a missing guard is retried as often as a present one is checked.
func guardDecision(wanted, have bool, checked, now time.Time) guardAction {
	switch {
	case !wanted || now.Sub(checked) < egressGuardCheckEvery:
		return guardNone
	case have:
		return guardEnsure
	default:
		return guardInstall
	}
}

// ensureEgressGuard puts back a guard a firewall reload or a hand flush removed.
//
// The bridge's interface is looked up again first: docker recreates a bridge under a new name
// (br-<id>) when a network is removed and made again with the same subnet, and Ensure would
// otherwise keep checking, and re-hooking, an interface that no longer exists. It returns the
// bridge now guarded - b, or the new one.
func (d *daemon) ensureEgressGuard(sandbox string, b fc.Bridge) fc.Bridge {
	g := d.guardForEgress()
	if g == nil {
		return b
	}

	if iface, err := g.Resolve(b.Gateway()); err == nil && iface != b.Bridge() {
		// The new interface is hooked BEFORE the old one is released, so there is never a moment
		// with no hook on the live bridge. The chain is shared (it is named by the gateway), and
		// Release leaves a chain another bridge's hook still jumps to. If the install fails the old
		// bridge stays recorded and the next check tries again.
		nb, ok := d.installEgressGuard(sandbox, b.Gateway())
		if !ok {
			return b
		}

		d.releaseEgressGuard(sandbox, b)

		return nb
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

	return b
}

// sweepOrphanEgressGuards removes the SBX-EG chains of bridges that no longer exist: a docker
// network removed while the daemon was down, or a daemon killed before it released, leaves its
// chain and its hooks behind, and nothing else would ever name them again. A chain is an orphan
// when no interface on this host holds the gateway its name decodes to, so a live bridge's is
// never touched, and so is one outside sbx's own egress block.
func (d *daemon) sweepOrphanEgressGuards() {
	g := d.guardForEgress()
	if g == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), egressGuardTimeout)
	defer cancel()

	removed, err := g.SweepEgress(ctx, provider.EgressBlock, func(gw string) bool {
		_, rerr := g.Resolve(gw)
		return rerr != nil
	})

	for _, gw := range removed {
		logs.Default.Info("", "", "egress guard: removed the chain of gone bridge %s", gw)
	}

	if err != nil && !errors.Is(err, fc.ErrNoFirewall) {
		logs.Default.Warn("", "", "egress guard sweep: %v", err)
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
