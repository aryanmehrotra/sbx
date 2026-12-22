package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/fc/hostcap"
)

// guardInstallTimeout bounds the install: iptables waits for the xtables lock (-w), and a create
// must not hang behind a host whose lock is held.
const guardInstallTimeout = 20 * time.Second

// startGuardTimeout bounds the check before a start. Shorter: a wake is waiting on it, and the
// daemon's pass repairs what this one had no time for.
const startGuardTimeout = 5 * time.Second

// guardEgressBridge closes the host to the guests of the docker egress bridge whose gateway is gw,
// before any container is on it. door is set for a bridge whose filter the daemon hosts, and opens
// that one port; a bridge of deny services opens none. The daemon installs the same guard
// (internal/daemon/egressguard.go, which also retries and repairs it), but that runs on a
// discovery pass AFTER the container is up: for that window a guest could reach the host's own
// addresses. Installing here, when the network exists and before a service is created on it,
// closes the window. Install is idempotent, so the daemon's pass finds a whole guard and leaves it.
//
// Only where the bridge is an interface of this machine (the caller checks the gateway is
// bindable, which on a VM-backed docker it is not) and the operator has not taken the host
// firewall (SBX_FC_FIREWALL=unmanaged). A failure is a warning, not a refusal, the way the
// firecracker path words it: refusing here would stop no packet, and the daemon retries. It is
// not a refusal for a second reason: a non-root user of the docker group cannot write iptables,
// and would be locked out of every filtered sandbox.
func guardEgressBridge(gw string, door, fresh bool) {
	if g := hostGuard(); g != nil {
		installEgressBridgeGuard(g, gw, door, fresh, warnStderr)
	}
}

// createGuard is what Create calls on a new bridge. A var for the same reason as ensureStartGuard.
var createGuard = guardEgressBridge

// ensureStartGuard is run before an existing container with an egress bridge is started. A var so
// that a test can see the call without writing iptables.
var ensureStartGuard = ensureEgressGuardOnStart

// ensureEgressGuardOnStart puts the bridge's guard back where a reboot or a firewall flush took it,
// before the container runs again: the daemon's repair comes after, and "sbx exec" needs no daemon
// at all. Only for a process that can write iptables. Another one would warn at every wake, and
// could not repair anything.
func ensureEgressGuardOnStart(ctx context.Context, gw string, door bool) {
	if !hostcap.NetAdmin() {
		return
	}

	g := hostGuard()
	if g == nil {
		return
	}

	b, err := g.EgressBridgeFor(gw, EgressBlock)
	if err != nil {
		if door || !errors.Is(err, fc.ErrNoInterface) {
			warnStderr(fmt.Sprintf("egress guard: %v; the host is open to this sandbox's guests", err))
		}

		return
	}

	b.NoDoor = !door

	if _, err := g.Ensure(ctx, b); err != nil {
		warnStderr(fmt.Sprintf("egress guard on %s could not be checked or repaired: %v", b.Iface, err))
	}
}

// hostGuard is this process's Guard for docker egress bridges, or nil where there is none to
// install: not Linux, or the operator's own firewall.
func hostGuard() *fc.Guard {
	if runtime.GOOS != "linux" {
		return nil
	}

	mode, err := fc.FirewallFromEnv(os.Getenv)
	if err != nil {
		// Not skipped: a typo must not read as "the operator owns the firewall".
		warnStderr(fmt.Sprintf("%v; the egress guard is installed as if it were unset", err))
	} else if mode == fc.FirewallUnmanaged {
		return nil
	}

	g := fc.NewGuard(EgressProxyPort)
	g.Lock = fc.HostLock // the daemon writes the same chains from another process

	return g
}

func warnStderr(msg string) { fmt.Fprintln(os.Stderr, "  warning: "+msg) }

// installEgressBridgeGuard is guardEgressBridge's body, with the guard and the warning given.
func installEgressBridgeGuard(g *fc.Guard, gw string, door, fresh bool, warn func(string)) {
	b, err := g.EgressBridgeFor(gw, EgressBlock)
	if err != nil {
		warn(fmt.Sprintf("egress guard: %v; the host is open to this sandbox's guests", err))
		return
	}

	b.NoDoor, b.Fresh = !door, fresh

	ctx, cancel := context.WithTimeout(context.Background(), guardInstallTimeout)
	defer cancel()

	if err := g.Install(ctx, b); err != nil {
		if errors.Is(err, fc.ErrNoFirewall) {
			warn(fmt.Sprintf("egress guard: %v, so this host's own addresses stay reachable from the sandbox. "+
				"Install iptables, or close INPUT from %s yourself and set SBX_FC_FIREWALL=unmanaged", err, b.Iface))

			return
		}

		warn(fmt.Sprintf("egress guard on %s: %v; the host stays open to this sandbox's guests until a "+
			"root `sbx serve` installs the guard. A caller that must not run untrusted work on an open host "+
			"should check `iptables -S %s` and `iptables -t mangle -S %s` for the chain first", b.Iface, err, b.Chain(), b.Chain()))

		return
	}

	if err := g.CloseIPv6(b); err != nil {
		warn(fmt.Sprintf("egress guard on %s covers IPv4 only: %v, so a service the host binds to [::] "+
			"answers its guests on the link-local address", b.Iface, err))
	}
}
