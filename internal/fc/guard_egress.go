package fc

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// EgressBridgeFor is the EgressBridge for the docker bridge whose gateway is gw, or an error when
// sbx must not write rules for it: a gateway that is not IPv4, or not inside block (sbx's own
// egress block, provider.EgressBlock), is a network somebody else made, and the guard closes
// bridges sbx owns and only those.
func (g *Guard) EgressBridgeFor(gw string, block netip.Prefix) (EgressBridge, error) {
	a, err := netip.ParseAddr(gw)
	if err != nil || !a.Is4() {
		return EgressBridge{}, fmt.Errorf("gateway %q is not an IPv4 address; the host guard covers IPv4 bridges only", gw)
	}

	if !block.Contains(a) {
		return EgressBridge{}, fmt.Errorf("gateway %s is outside sbx's egress block %s: that bridge is not sbx's to guard", gw, block)
	}

	iface, err := g.Resolve(gw)
	if err != nil {
		return EgressBridge{}, err
	}

	return EgressBridge{Iface: iface, GW: gw}, nil
}

// Resolve is the host interface that holds gw: Iface, or IfaceFor where it is not set.
func (g *Guard) Resolve(gw string) (string, error) {
	if g.Iface != nil {
		return g.Iface(gw)
	}

	return IfaceFor(gw)
}

// OrphanChain is an SBX-EG chain found on the host: the gateway its name decodes to, and every
// bridge its hook rules name (none when no hook was found, so the chain is never reached). There
// can be more than one: docker renames a bridge it makes again on the same subnet.
type OrphanChain struct {
	GW     string
	Ifaces []string
}

// EgressChainGateway decodes the gateway from an SBX-EG<a>-<b>-<c>-<d> chain name.
func EgressChainGateway(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, "SBX-EG")
	if !ok {
		return "", false
	}

	parts := strings.Split(rest, "-")
	if len(parts) != 4 {
		return "", false
	}

	for _, p := range parts {
		if n, err := strconv.Atoi(p); err != nil || n < 0 || n > 255 || strconv.Itoa(n) != p {
			return "", false
		}
	}

	return strings.Join(parts, "."), true
}

// ParseEgressChains reads `iptables -S` output (any number of tables concatenated) for the
// docker egress guard's chains: each `-N SBX-EG...` line, and every `-i <bridge> -j SBX-EG...`
// hook. A chain whose name does not decode is not sbx's and is ignored.
func ParseEgressChains(out string) []OrphanChain {
	byChain := map[string]*OrphanChain{}

	var order []string

	get := func(name string) *OrphanChain {
		gw, ok := EgressChainGateway(name)
		if !ok {
			return nil
		}

		if c, ok := byChain[name]; ok {
			return c
		}

		byChain[name] = &OrphanChain{GW: gw}
		order = append(order, name)

		return byChain[name]
	}

	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "-N" {
			get(f[1])

			continue
		}

		var iface, jump string

		for i := 0; i+1 < len(f); i++ {
			switch f[i] {
			case "-i":
				iface = f[i+1]
			case "-j":
				jump = f[i+1]
			}
		}

		if c := get(jump); c != nil && iface != "" && len(f) > 0 && f[0] == "-A" && !slices.Contains(c.Ifaces, iface) {
			c.Ifaces = append(c.Ifaces, iface)
		}
	}

	found := make([]OrphanChain, 0, len(order))
	for _, n := range order {
		found = append(found, *byChain[n])
	}

	return found
}

// EgressChains lists the docker egress guard's chains in the filter and mangle tables.
func (g *Guard) EgressChains(ctx context.Context) ([]OrphanChain, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.egressChains(ctx)
}

func (g *Guard) egressChains(ctx context.Context) ([]OrphanChain, error) {
	var all []string

	for _, table := range []string{"", "mangle"} {
		args := []string{"-S"}
		if table != "" {
			args = []string{"-t", table, "-S"}
		}

		out, err := g.Run(ctx, args...)
		if err != nil {
			return nil, err
		}

		all = append(all, out)
	}

	// One pass over both tables' listings: a chain has one name in each, so its hooks union.
	return ParseEgressChains(strings.Join(all, "\n")), nil
}

// SweepEgress removes what is left of docker egress bridges that are gone, and returns the
// gateways it cleared. A gateway no interface holds (ErrNoInterface, never a failure to look)
// loses its chain and every hook to it; one that is held keeps its chain and loses only the hooks
// of other interfaces, the names the bridge had before. Only a chain whose gateway is inside block
// (sbx's own egress block) is looked at: a name that merely decodes, SBX-EG10-0-0-1, is not a
// bridge sbx made. The whole sweep - the listing and every release - holds the cross-process lock
// once, so a create installing a guard cannot slip between them.
func (g *Guard) SweepEgress(ctx context.Context, block netip.Prefix) ([]string, error) {
	var removed []string

	err := g.locked(ctx, func() error {
		chains, err := g.egressChains(ctx)
		if err != nil {
			return err
		}

		var errs []error

		for _, c := range chains {
			if a, perr := netip.ParseAddr(c.GW); perr != nil || !block.Contains(a) {
				continue
			}

			cur, rerr := g.Resolve(c.GW)
			gone := errors.Is(rerr, ErrNoInterface)

			if rerr != nil && !gone {
				errs = append(errs, fmt.Errorf("looking for the bridge of %s: %w", c.GW, rerr))
				continue
			}

			ifaces := c.Ifaces
			if gone && len(ifaces) == 0 {
				ifaces = []string{""} // a chain nothing jumps to: only the chain to remove
			}

			failed := false

			for _, i := range ifaces {
				if !gone && i == cur {
					continue
				}

				if err := g.release(ctx, EgressBridge{Iface: i, GW: c.GW}); err != nil {
					errs = append(errs, fmt.Errorf("gone bridge %s: %w", c.GW, err))
					failed = true
				}
			}

			if gone && !failed {
				removed = append(removed, c.GW)
			}
		}

		return errors.Join(errs...)
	})

	return removed, err
}
