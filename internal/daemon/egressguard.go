package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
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

// egressGuardTimeout bounds one pass's install, check or release: iptables waits for the xtables lock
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
		if err != nil {
			// Not skipped: a typo must not read as "the operator owns the firewall".
			logs.Default.Warn("", "", "%v; the egress guard is installed as if it were unset", err)
		} else if mode == fc.FirewallUnmanaged {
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

// egressGuard is the host guard of one docker egress bridge, tracked by gateway from the units
// discovery finds: a hosted filter's, or a deny service's.
type egressGuard struct {
	sandbox string
	door    bool      // some service on the bridge is filtered by a filter this daemon hosts
	bridge  fc.Bridge // nil until an install succeeds, so a failed one is retried
	checked time.Time // when the last install or Ensure was started
}

// planEgressGuards updates the tracked guards from what discovery found and returns the iptables
// work to run once d.mu is released. Callers hold d.mu.
//
// A guard is released only when its bridge is gone. A gateway missing from a pass says much less:
// a recreate removes the container before it runs the new one, and a handover to "serve --only"
// stops this daemon seeing units whose bridge is up and whose guests are running.
func (d *daemon) planEgressGuards(found []provider.Unit, now time.Time) (ops []func(context.Context)) {
	wanted := map[string]*egressGuard{}

	want := func(gw, sandbox string, door bool) {
		w := wanted[gw]
		if w == nil {
			w = &egressGuard{sandbox: sandbox}
			wanted[gw] = w
		}

		w.door = w.door || door
	}

	for _, u := range found {
		if u.EgressBridge != "" {
			continue // an sbx-owned bridge: the firecracker provider guards it
		}

		if u.EgressGateway != "" && u.EgressStat == "" {
			want(u.EgressGateway, u.Sandbox, true)
		}

		if u.EgressDenyGateway != "" {
			want(u.EgressDenyGateway, u.Sandbox, false)
		}
	}

	if d.guards == nil {
		d.guards = map[string]*egressGuard{}
	}

	for gw, w := range wanted {
		s := d.guards[gw]

		switch {
		case s == nil:
			d.guards[gw] = w
		case w.door && !s.door: // a filtered service joined: install again, with the port
			s.door, s.bridge, s.checked = true, nil, time.Time{}
		}

		d.guards[gw].sandbox = w.sandbox
	}

	for gw, s := range d.guards {
		w := wanted[gw]
		if w == nil {
			gw, sandbox, b := gw, s.sandbox, s.bridge
			ops = append(ops, d.guardOp(func() {}, func(ctx context.Context) { d.releaseIfGone(ctx, gw, sandbox, b) }))
		}

		switch guardDecision(true, s.bridge != nil, s.checked, now) {
		case guardEnsure:
			s.checked = now
			state, gateway, sandbox, b := s, gw, s.sandbox, s.bridge

			var door *bool // what the units of this pass want; nil when none does
			if w != nil {
				wants := w.door
				door = &wants
			}

			ops = append(ops, d.guardOp(func() { state.checked = time.Time{} }, func(ctx context.Context) {
				if d.tracked(gateway, state) {
					d.setGuard(state, d.ensureEgressGuard(ctx, sandbox, b, door), door)
				}
			}))
		case guardInstall:
			s.checked = now
			state, sandbox, gateway, door := s, s.sandbox, gw, s.door
			ops = append(ops, d.guardOp(func() { state.checked = time.Time{} }, func(ctx context.Context) {
				// Forgotten by releaseIfGone, queued before this: the bridge is gone, and there
				// is nothing to install and no open host to warn of.
				if !d.tracked(gateway, state) {
					return
				}

				if b, ok := d.installGuard(ctx, sandbox, gateway, door, false); ok {
					d.setGuard(state, b, nil)
				}
			}))
		}
	}

	// Chains left by bridges that went while nothing was watching. Last, so that a slow sweep
	// never takes the pass's time from an install or a repair; it skips a chain whose bridge is up.
	if now.Sub(d.egressSwept) >= egressGuardCheckEvery {
		d.egressSwept = now
		ops = append(ops, d.guardOp(func() { d.egressSwept = time.Time{} }, d.sweepOrphanEgressGuards))
	}

	return ops
}

// guardOp is one piece of a pass's iptables work. The pass has one deadline for all of it; a
// piece it left no time to start calls notRun, under d.mu, so that the next pass does it. One cut
// short part way waits for the usual check instead: on a stuck host, retrying it on every pass
// would hold each pass for the whole deadline.
func (d *daemon) guardOp(notRun func(), run func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		if ctx.Err() != nil {
			d.mu.Lock()
			defer d.mu.Unlock()

			notRun()

			return
		}

		run(ctx)
	}
}

func (d *daemon) tracked(gw string, s *egressGuard) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.guards[gw] == s
}

// setGuard records the bridge now guarded. door is what the units want of it, nil when none does:
// a new bridge was guarded that way, closed when nil, so the tracked one must not remember the old
// bridge's door, and a filtered service seen later installs it.
func (d *daemon) setGuard(s *egressGuard, b fc.Bridge, door *bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if s.bridge != nil && b != nil && s.bridge.Bridge() != b.Bridge() {
		s.door = door != nil && *door
	}

	s.bridge = b
}

// releaseIfGone forgets and releases the guard of a gateway no unit asks for any more, once no
// interface holds it. While one does, the guard stays and goes on being checked.
func (d *daemon) releaseIfGone(ctx context.Context, gw, sandbox string, b fc.Bridge) {
	g := d.guardForEgress()
	if g != nil {
		if _, err := g.Resolve(gw); !errors.Is(err, fc.ErrNoInterface) {
			return
		}
	}

	d.mu.Lock()
	delete(d.guards, gw)
	d.mu.Unlock()

	d.guardWarnChanged(gw, "")

	if b != nil {
		d.releaseEgressGuard(ctx, sandbox, b)
	}
}

// installEgressGuard is installGuard for a bridge with a filter behind it.
func (d *daemon) installEgressGuard(ctx context.Context, sandbox, gw string) (fc.Bridge, bool) {
	return d.installGuard(ctx, sandbox, gw, true, false)
}

// installGuard closes this host to the guests of the docker bridge whose gateway is gw, except
// for the filter's port when door is set. It reports the bridge it guarded, or false when it
// guarded none.
//
// A failure is logged as a warning and not a refusal: the sandbox is already running when the
// daemon reconciles it, and refusing here would stop no packet. The caller that needs the
// guard (ZopDay's agent runner) checks for the chain before it starts work.
func (d *daemon) installGuard(ctx context.Context, sandbox, gw string, door, fresh bool) (fc.Bridge, bool) {
	b, ok, warn := d.tryInstallEgressGuard(ctx, sandbox, gw, door, fresh)
	if !ok && warn != "" && ctx.Err() != nil {
		warn = fmt.Sprintf("egress guard on %s is not installed yet, it could not be done in time: the host "+
			"may be open to this sandbox's guests until a later check installs it", gw)
	}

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

func guardTimedOut(on string) string {
	return fmt.Sprintf("egress guard on %s could not be checked in time; it is tried again", on)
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
func (d *daemon) tryInstallEgressGuard(ctx context.Context, sandbox, gw string, door, fresh bool) (fc.Bridge, bool, string) {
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
		// A deny service's bridge no interface here holds is inside docker's VM (Docker Desktop):
		// there is no host side of it to close.
		if !door && errors.Is(err, fc.ErrNoInterface) {
			return nil, false, ""
		}

		return nil, false, fmt.Sprintf("egress guard: %v; the host is open to this sandbox's guests", err)
	}

	b.NoDoor, b.Fresh = !door, fresh
	iface := b.Iface

	err = g.Install(ctx, b)
	b.Fresh = false // said once: a later repair keeps a door another process adds

	if err != nil {
		if errors.Is(err, fc.ErrNoFirewall) {
			return nil, false, fmt.Sprintf("egress guard: %v, so this host's own addresses stay reachable "+
				"from the sandbox. Install iptables, or close INPUT from %s yourself and set "+
				"SBX_FC_FIREWALL=unmanaged", err, iface)
		}

		return nil, false, fmt.Sprintf("egress guard on %s: %v. Check `iptables -S %s` and "+
			"`iptables -t mangle -S %s`; the host is open to this sandbox's guests until it is installed",
			iface, err, b.Chain(), b.Chain())
	}

	except := ""
	if door {
		except = fmt.Sprintf(" except %s:%d", gw, g.Port)
	}

	logs.Default.Info(sandbox, "", "egress guard on %s: host closed%s", iface, except)

	// The chains are IPv4 only. A guest's kernel brings up an fe80:: address on its own, and a
	// host service bound to [::] answers it, so IPv6 is turned off on the bridge.
	if err := g.CloseIPv6(b); err != nil {
		return b, true, ipv6Warning(iface, err)
	}

	return b, true, ""
}

func ipv6Warning(iface string, err error) string {
	return fmt.Sprintf("egress guard on %s covers IPv4 only: %v, so a service the host binds to [::] answers "+
		"its guests on the link-local address. Set net.ipv6.conf.%s.disable_ipv6=1 or bind that service to IPv4",
		iface, err, iface)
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
func (d *daemon) ensureEgressGuard(ctx context.Context, sandbox string, b fc.Bridge, want *bool) fc.Bridge {
	g := d.guardForEgress()
	if g == nil {
		return b
	}

	iface, rerr := g.Resolve(b.Gateway())
	if errors.Is(rerr, fc.ErrNoInterface) {
		return b // nothing to guard: hooking a name no interface has would only be swept away
	}

	if rerr == nil && iface != b.Bridge() {
		// The new interface is hooked BEFORE the old one is released, so there is never a moment
		// with no hook on the live bridge. The chain is shared (it is named by the gateway), and
		// Release leaves a chain another bridge's hook still jumps to. If the install fails the old
		// bridge stays recorded and the next check tries again.
		// A new interface is a new network: its door is what the units want now, none when no unit
		// is here to say, and a port left in the chain by the old one is not carried over.
		door := want != nil && *want

		nb, ok := d.installGuard(ctx, sandbox, b.Gateway(), door, true)
		if !ok {
			return b
		}

		d.releaseEgressGuard(ctx, sandbox, b)

		return nb
	}

	repaired, err := g.Ensure(ctx, b)
	if err == nil {
		d.guardWarnChanged(b.Gateway(), "") // so that the same failure, back again, is logged
	}

	switch {
	case errors.Is(err, fc.ErrIPv6On):
		if warn := ipv6Warning(b.Bridge(), err); d.guardWarnChanged(b.Gateway(), warn) {
			logs.Default.Warn(sandbox, "", "%s", warn)
		}
	case err != nil:
		warn := fmt.Sprintf("egress guard on %s could not be checked or repaired: %v", b.Bridge(), err)
		if ctx.Err() != nil {
			warn = guardTimedOut(b.Bridge())
		}

		if d.guardWarnChanged(b.Gateway(), warn) {
			logs.Default.Warn(sandbox, "", "%s", warn)
		}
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
func (d *daemon) sweepOrphanEgressGuards(ctx context.Context) {
	g := d.guardForEgress()
	if g == nil {
		return
	}

	removed, err := g.SweepEgress(ctx, provider.EgressBlock)

	for _, gw := range removed {
		logs.Default.Info("", "", "egress guard: removed the chain of gone bridge %s", gw)
	}

	switch {
	case err == nil:
		d.guardWarnChanged("sweep", "")
	case errors.Is(err, fc.ErrNoFirewall):
	case ctx.Err() != nil:
		if d.guardWarnChanged("sweep", "timeout") {
			logs.Default.Warn("", "", "egress guard sweep did not finish in time; it is tried again")
		}
	case d.guardWarnChanged("sweep", err.Error()):
		logs.Default.Warn("", "", "egress guard sweep: %v", err)
	}
}

// releaseEgressGuard removes a gone bridge's rules, so a host with no filtered or deny docker
// sandbox carries no rule of sbx's.
func (d *daemon) releaseEgressGuard(ctx context.Context, sandbox string, b fc.Bridge) {
	g := d.guardForEgress()
	if g == nil {
		return
	}

	if err := g.Release(ctx, b); err != nil {
		logs.Default.Warn(sandbox, "", "egress guard on %s could not be removed: %v", b.Bridge(), err)
	}
}

// warnShadowedWiden says so once when --vm-egress-allow names addresses hostedRefuse never
// opens, which would otherwise be ignored in silence.
func warnShadowedWiden(widen []netip.Prefix) {
	var shadowed []string

	for _, w := range widen {
		for _, never := range []netip.Prefix{fc.Plan, provider.EgressBlock} {
			if w.Overlaps(never) {
				shadowed = append(shadowed, fmt.Sprintf("%s (overlaps %s)", w, never))
			}
		}
	}

	if len(shadowed) > 0 {
		logs.Default.Warn("", "", "--vm-egress-allow %s: sbx's own sandbox addresses are never opened, "+
			"so that part is ignored", strings.Join(shadowed, ", "))
	}
}

// hostedRefuse is the Refuse of a filter this daemon hosts, a microVM's or a docker sandbox's:
// both refuse the microVMs' plan and sbx's egress block, which no widening opens, and private
// ranges and every subnet this host is on unless the operator widens them (--vm-egress-allow). Any
// filter hosted here dials as this daemon, so the sandbox's policy, written by its API caller,
// opens none of it.
func hostedRefuse(widen []netip.Prefix) func(netip.Addr) bool {
	return egress.VMRefuse(widen, fc.Plan, provider.EgressBlock)
}
