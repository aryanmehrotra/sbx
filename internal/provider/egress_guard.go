package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/aryanmehrotra/sbx/internal/fc"
)

// guardInstallTimeout bounds the install: iptables waits for the xtables lock (-w), and a create
// must not hang behind a host whose lock is held.
const guardInstallTimeout = 20 * time.Second

// guardEgressBridge closes the host to the guests of the docker egress bridge whose gateway is gw,
// before any container is on it. The daemon installs the same guard when it hosts the filter
// (internal/daemon/egressguard.go, which also retries and repairs it), but that runs on a
// discovery pass AFTER the container is up: for that window a guest could reach the host's own
// addresses. Installing here, when the network exists and before a service is created on it,
// closes the window. Install is idempotent, so the daemon's pass finds a whole guard and leaves it.
//
// Only where the daemon will host the filter on this machine (the caller checks the gateway is
// bindable, which on a VM-backed docker it is not) and the operator has not taken the host
// firewall (SBX_FC_FIREWALL=unmanaged). A failure is a warning, not a refusal, the way the
// firecracker path words it: refusing here would stop no packet, and the daemon retries. It is
// not a refusal for a second reason: a non-root user of the docker group cannot write iptables,
// and would be locked out of every filtered sandbox.
func guardEgressBridge(gw string) {
	if runtime.GOOS != "linux" {
		return
	}

	if mode, err := fc.FirewallFromEnv(os.Getenv); err != nil || mode == fc.FirewallUnmanaged {
		return
	}

	g := fc.NewGuard(EgressProxyPort)
	g.Lock = fc.HostLock // the daemon writes the same chains from another process

	installEgressBridgeGuard(g, gw, func(msg string) {
		fmt.Fprintln(os.Stderr, "  warning: "+msg)
	})
}

// installEgressBridgeGuard is guardEgressBridge's body, with the guard and the warning given.
func installEgressBridgeGuard(g *fc.Guard, gw string, warn func(string)) {
	b, err := g.EgressBridgeFor(gw, EgressBlock)
	if err != nil {
		warn(fmt.Sprintf("egress guard: %v; the host is open to this sandbox's guests", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), guardInstallTimeout)
	defer cancel()

	if err := g.Install(ctx, b); err != nil {
		if errors.Is(err, fc.ErrNoFirewall) {
			warn("egress guard: iptables is not on PATH, so this host's own addresses stay reachable " +
				"from the sandbox. Install iptables, or close INPUT from " + b.Iface +
				" yourself and set SBX_FC_FIREWALL=unmanaged")

			return
		}

		warn(fmt.Sprintf("egress guard on %s: %v; the host stays open to this sandbox's guests until a "+
			"root `sbx serve` installs the guard. A caller that must not run untrusted work on an open host "+
			"should check `iptables -S %s` and `iptables -t mangle -S %s` for the chain first", b.Iface, err, b.Chain(), b.Chain()))

		return
	}

	if g.EgressIPv6On(b) {
		warn(fmt.Sprintf("egress guard on %s covers IPv4 only: IPv6 is enabled on the bridge, so a "+
			"service the host binds to [::] answers its guests on the link-local address", b.Iface))
	}
}
