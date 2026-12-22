package fc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Guard closes the host to a sandbox's guests, except for the one door they are meant to have.
//
// A guest's bridge has no NAT, so nothing routed leaves - but the host itself is ON the bridge,
// at 10.231.<slot>.1, and a service the host binds to 0.0.0.0 (sshd, a database, the docker API
// on tcp) answers a guest there. The host's INPUT chain is the only thing that decides that, and
// sbx wrote nothing to it, so it was the operator's to close (SECURITY.md).
//
// Now sbx closes it for the bridges it owns, and only those. Each bridge gets its own chain,
// SBX-FC<slot>, in two tables, each reached by rules at the top of that table's built-in chains
// that match the bridge by name:
//
//	mangle:
//	-A SBX-FC<slot> -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN   replies
//	-A SBX-FC<slot> -p tcp -d 10.231.<slot>.1 --dport <filter> -j RETURN   the egress filter
//	-A SBX-FC<slot> -j DROP                                                everything else
//	-I PREROUTING 1 -i sbxfc<slot> -j SBX-FC<slot>
//	-I FORWARD 1 -i sbxfc<slot> -j DROP
//	-I FORWARD 1 -o sbxfc<slot> -j DROP
//	filter:
//	-A SBX-FC<slot> -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN   replies to the host
//	-A SBX-FC<slot> -p tcp -d 10.231.<slot>.1 --dport <filter> -j ACCEPT   the egress filter
//	-A SBX-FC<slot> -j DROP                                                everything else
//	-I INPUT 1 -i sbxfc<slot> -j SBX-FC<slot>
//
// INPUT alone is not enough. Docker's nat PREROUTING DNATs every packet addressed to a local
// address (addrtype LOCAL) and a published port onto the container behind it, so a guest dialling
// 10.231.<slot>.1:<published port> becomes FORWARD traffic that DOCKER's filter chain accepts -
// and never reaches INPUT. A container's own IP and a kube-proxy NodePort are the same story. The
// mangle chain runs after conntrack and before nat, so it drops what a guest starts before DNAT
// can rewrite it; docker writes nothing to mangle, so a docker restart cannot reorder it. The
// FORWARD drops say the rest: a guest's bridge has no NAT and no route, the host reaches its
// guests as OUTPUT, and nothing is ever meant to be forwarded from or to it.
//
// Replies RETURN rather than ACCEPT, so the host's own rules still decide the traffic it
// started (the wake proxy dialling a guest). The filter port is ACCEPTed in filter, so a host
// whose INPUT policy is DROP still lets a guest reach its filter. Nothing outside those names is
// read, written or reordered, and all of it goes away with the bridge (Release), so a host with
// no microVM sandbox has no rule of sbx's at all.
//
// It is made when the bridge is made, and checked (Ensure: `-C` only, no write while it is whole)
// on every wake and every daemon reconcile, so a rule flushed by hand, or by a firewall reload,
// is put back within one refresh interval rather than staying gone until the sandbox is recreated.
//
// On a docker egress bridge the mangle chain also drops, first, anything whose source is not in the
// bridge's /24: the hosted filter trusts the source address to say which sandbox is asking.
//
// IPv6 is closed by disabling it on the bridge: a guest kernel brings up an fe80:: address on its
// own, and the host's bridge would answer it with every service bound to [::]. It is checked with
// the rest - Ensure reads disable_ipv6 back and re-asserts it, and a bridge where it cannot be made
// 1 again refuses its VMs like a missing rule does.
type Guard struct {
	// Run executes iptables with args. A field so tests see the commands without a netns.
	Run func(ctx context.Context, args ...string) (string, error)

	// Sysctl writes value to a /proc/sys path. A field for the same reason.
	Sysctl func(path, value string) error

	// ProcSys is where the sysctls are read and written: "" is /proc/sys. A field so tests use a
	// directory of their own.
	ProcSys string

	// Iface finds the host interface that holds a gateway: nil is IfaceFor. A field so tests
	// need no bridge.
	Iface func(gw string) (string, error)

	// Port is the one the guests may reach on their gateway: the egress filter's.
	Port int

	// Lock, when set, is taken around every change and check (Install, Release, Ensure, the
	// sweep) and released after it: the one cross-process lock for a chain that `sbx create` and
	// `sbx serve` both write. nil is no lock, which is right for a microVM bridge (one process
	// owns it) and for a test. A lock that cannot be taken stops the change.
	Lock func(ctx context.Context) (unlock func(), err error)

	mu sync.Mutex
}

// ErrNoFirewall is a host without iptables: nothing can be installed, and the warning stands.
var ErrNoFirewall = errors.New("iptables was not found on PATH, in /usr/sbin or in /sbin")

// ErrNoInterface is a gateway no interface on this host holds: the bridge is gone. It is returned
// only when every interface's addresses could be read, so it never stands for "could not look".
var ErrNoInterface = errors.New("no interface on this host holds the gateway")

// ErrIPv6On is a bridge whose IPv6 could not be turned off.
var ErrIPv6On = errors.New("IPv6 could not be turned off")

// sbinDirs are where iptables is looked for when PATH lacks it: a non-root user's PATH usually
// has neither, and "install iptables" is the wrong advice on a host that has it.
var sbinDirs = []string{"/usr/sbin", "/sbin"}

// findIptables is iptables on PATH, else in sbinDirs.
func findIptables() (string, error) {
	if bin, err := exec.LookPath("iptables"); err == nil {
		return bin, nil
	}

	for _, d := range sbinDirs {
		if bin, err := exec.LookPath(filepath.Join(d, "iptables")); err == nil {
			return bin, nil
		}
	}

	return "", ErrNoFirewall
}

// NewGuard runs the real iptables, waiting for the xtables lock rather than failing on it.
func NewGuard(port int) *Guard {
	return &Guard{
		Port: port,
		Run: func(ctx context.Context, args ...string) (string, error) {
			bin, err := findIptables()
			if err != nil {
				return "", err
			}

			out, err := exec.CommandContext(ctx, bin, append([]string{"-w"}, args...)...).CombinedOutput()
			if err != nil {
				return string(out), fmt.Errorf("iptables %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}

			return string(out), nil
		},
		Sysctl: func(path, value string) error { return os.WriteFile(path, []byte(value), 0o644) },
	}
}

// Bridge is what a Guard closes: an interface the host is on, the gateway address its one door
// is bound to, the chain name the guard writes under, and whether the bridge may carry routed
// traffic at all.
type Bridge interface {
	Bridge() string
	Gateway() string
	Chain() string

	// Unrouted is true for a bridge nothing is ever forwarded from or to (a microVM's), which
	// also gets the FORWARD drops. A docker egress bridge is false: docker publishes ports into
	// it, and an inbound published port is FORWARD traffic the drops would cut.
	Unrouted() bool
}

// Chain is the per-bridge chain's name. The same name in each table the guard writes to: tables
// have separate namespaces, and one name makes `iptables-save | grep SBX-FC5` find all of it.
func (a Addr) Chain() string { return "SBX-FC" + strconv.Itoa(a.Slot) }

// Unrouted: a microVM bridge has no NAT and no route, and the host reaches its guests as OUTPUT.
func (a Addr) Unrouted() bool { return true }

// EgressBridge is a docker sandbox's no-NAT egress bridge whose filter this daemon hosts on the
// bridge's gateway: Iface is the host interface that holds Gateway.
//
// It needs the same guard as a microVM's bridge, and for the same reason. Without masquerade
// nothing routed leaves, but the host is on the bridge: measured 2026-12-21 on Ubuntu 22.04
// (docker 29, sbx v0.18.0, gVisor), a sandbox with a deny policy reached the VM's own private
// address on two ports and a collector on 172.17.0.1:4318, by dialling them directly. The mangle
// chain drops what the guest starts before docker's DNAT, and INPUT drops what reaches the host.
type EgressBridge struct {
	Iface, GW string

	// NoDoor is a bridge with no filter behind it (every service on it declares egress deny):
	// the guard opens no port to the host at all. A chain that already has the filter's port
	// keeps it (install), because a deny service and a filtered one of the same sandbox share
	// the bridge, and whichever was made second must not close the other's door.
	NoDoor bool

	// Fresh is a bridge that was just made: whatever a chain of this name holds was left by an
	// older bridge on the same /24, so NoDoor is taken as said and that chain's port is not kept.
	Fresh bool
}

func (b EgressBridge) Bridge() string  { return b.Iface }
func (b EgressBridge) Gateway() string { return b.GW }
func (b EgressBridge) Unrouted() bool  { return false }

// Chain is SBX-EG<a>-<b>-<c>-<d> of the gateway: sbx gives each sandbox a /24 of its own block
// (provider.EgressBlock), so the gateway names the bridge, and the name stays under iptables'
// 28 characters (21 at most) whatever docker calls the interface.
//
// All four octets, not the last three: the block is two /16s (198.18 and 198.19), and a name that
// dropped the first octet gave 198.18.5.1 and 198.19.5.1 the same chain - the second sandbox's
// install would then reuse or flush the first one's. A gateway that is not IPv4 has no name, and
// Install refuses an empty one rather than writing rules under a made-up chain.
func (b EgressBridge) Chain() string {
	a, err := netip.ParseAddr(b.GW)
	if err != nil || !a.Is4() {
		return ""
	}

	o := a.As4()

	return fmt.Sprintf("SBX-EG%d-%d-%d-%d", o[0], o[1], o[2], o[3])
}

// Peers is the bridge's own /24 (egressSubnetBits in internal/provider: sbx gives each sandbox
// one), "" for a gateway that is not IPv4. With br_netfilter loaded, a frame one service of the
// sandbox sends another is bridged and still traverses mangle PREROUTING on the bridge, where the
// chain's final DROP would cut it: the chain lets traffic for the subnet through, except what is
// addressed to the gateway, which is the host.
func (b EgressBridge) Peers() string {
	a, err := netip.ParseAddr(b.GW)
	if err != nil || !a.Is4() {
		return ""
	}

	return netip.PrefixFrom(a, egressBridgeBits).Masked().String()
}

// egressBridgeBits is the prefix length of a docker egress bridge's subnet. It repeats
// provider.egressSubnetBits, which fc cannot import; a provider test pins the two together.
const egressBridgeBits = 24

// IfaceFor is the host interface that holds gw, read from the host's interfaces. A gateway no
// interface holds is an error: there is nothing to guard, and nothing to bind a filter to either.
func IfaceFor(gw string) (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}

	var unread error

	for _, i := range ifaces {
		addrs, err := i.Addrs()
		if err != nil {
			unread = fmt.Errorf("reading the addresses of %s: %w", i.Name, err)
			continue
		}

		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.String() == gw {
				return i.Name, nil
			}
		}
	}

	if unread != nil {
		return "", unread
	}

	return "", fmt.Errorf("%w %s", ErrNoInterface, gw)
}

// share is one table's part of the guard: a chain of the guard's own, and the rules at the top of
// that table's built-in chains that send the bridge's traffic to it (or drop it outright).
type share struct {
	table string     // "" is filter
	rules [][]string // the chain's contents, in order
	hooks [][]string // {built-in chain, rule...}, each inserted at position 1
}

// shares is the whole guard for a, built only from a's integers and the filter port.
func (g *Guard) shares(a Bridge) []share {
	br, chain, gw, port := a.Bridge(), a.Chain(), a.Gateway(), strconv.Itoa(g.Port)

	s := []share{
		{
			// Before nat: docker's PREROUTING DNATs a guest's packet for 10.231.<slot>.1:<a
			// published port> onto a container, after which it is FORWARD traffic that DOCKER
			// accepts and INPUT never sees. Mangle runs after conntrack (so a reply to the host's
			// own dial is known as one) and before nat, and docker writes nothing to it.
			table: "mangle",
			rules: [][]string{
				{"-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "RETURN"},
				{"-p", "tcp", "-d", gw, "--dport", port, "-j", "RETURN"},
				{"-j", "DROP"},
			},
			hooks: [][]string{
				// A guest has no route anywhere, and nothing is routed to it: the bridge has no
				// NAT and is reached only by the host itself, which is OUTPUT, not FORWARD.
				{"FORWARD", "-o", br, "-j", "DROP"},
				{"FORWARD", "-i", br, "-j", "DROP"},
				{"PREROUTING", "-i", br, "-j", chain},
			},
		},
		{
			table: "",
			rules: [][]string{
				{"-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "RETURN"},
				{"-p", "tcp", "-d", gw, "--dport", port, "-j", "ACCEPT"},
				{"-j", "DROP"},
			},
			hooks: [][]string{{"INPUT", "-i", br, "-j", chain}},
		},
	}

	// A docker egress bridge keeps FORWARD: an inbound published port is forwarded INTO it, and
	// what a guest starts is already dropped in mangle PREROUTING, before it could be routed.
	if !a.Unrouted() {
		s[0].hooks = s[0].hooks[2:]
	}

	if e, ok := a.(EgressBridge); ok && e.NoDoor {
		for i := range s {
			s[i].rules = slices.DeleteFunc(s[i].rules, func(r []string) bool { return slices.Contains(r, "--dport") })
		}
	}

	// Traffic between the sandbox's own services. With br_netfilter a bridged frame is seen by
	// PREROUTING too, and the final DROP would cut service-to-service traffic. iptables takes one
	// -d per rule, so "the subnet except the gateway" is two rules in this order: the gateway is
	// dropped first (the host, which the filter port above already let through), then the rest of
	// the subnet returns. Mangle only: the filter table's INPUT sees only what is for the host.
	if p, ok := a.(interface{ Peers() string }); ok && p.Peers() != "" {
		last := len(s[0].rules) - 1
		s[0].rules = slices.Concat(s[0].rules[:last],
			[][]string{{"-d", gw, "-j", "DROP"}, {"-d", p.Peers(), "-j", "RETURN"}},
			s[0].rules[last:])
		// First, before replies: a guest may hold NET_RAW or add itself an address.
		s[0].rules = slices.Concat([][]string{{"!", "-s", p.Peers(), "-j", "DROP"}}, s[0].rules)
	}

	return s
}

// CloseIPv6 turns IPv6 off on a's bridge when it is on, and writes nothing when it is already off
// or the kernel has none. The error wraps ErrIPv6On.
func (g *Guard) CloseIPv6(a Bridge) error {
	if off, err := g.IPv6Off(a); err == nil && off {
		return nil
	}

	if err := g.NoIPv6(a); err != nil {
		return fmt.Errorf("%w on %s: %w", ErrIPv6On, a.Bridge(), err)
	}

	return nil
}

// ipt runs iptables against table ("" is filter).
func (g *Guard) ipt(ctx context.Context, table string, args ...string) error {
	if table != "" {
		args = append([]string{"-t", table}, args...)
	}

	_, err := g.Run(ctx, args...)

	return err
}

func (g *Guard) procSys() string {
	if g.ProcSys == "" {
		return "/proc/sys"
	}

	return g.ProcSys
}

// ipv6Path is a's bridge's disable_ipv6.
func (g *Guard) ipv6Path(a Bridge) string {
	return filepath.Join(g.procSys(), "net", "ipv6", "conf", a.Bridge(), "disable_ipv6")
}

// NoIPv6 turns IPv6 off on the bridge, and reads it back: a write that did not take is an error,
// not a guard. Called before the bridge is up, so its link-local address is never assigned, and
// again by Ensure on every wake and reconcile. A kernel built without IPv6 has nothing to turn off.
func (g *Guard) NoIPv6(a Bridge) error {
	err := g.Sysctl(g.ipv6Path(a), "1")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	off, rerr := g.IPv6Off(a)

	switch {
	case rerr != nil:
		return errors.Join(err, rerr)
	case !off:
		return errors.Join(err, fmt.Errorf("%s still reads other than 1 after it was set", g.ipv6Path(a)))
	}

	return nil
}

// IPv6Off reports whether a's bridge has IPv6 disabled, reading and writing nothing else: true on
// a kernel with no IPv6 at all (no net/ipv6 under /proc/sys). A bridge whose file is missing on a
// kernel that has IPv6 is not off.
func (g *Guard) IPv6Off(a Bridge) (bool, error) {
	b, err := os.ReadFile(g.ipv6Path(a))

	switch {
	case err == nil:
		return strings.TrimSpace(string(b)) == "1", nil
	case !errors.Is(err, os.ErrNotExist):
		return false, err
	}

	if _, serr := os.Stat(filepath.Join(g.procSys(), "net", "ipv6")); errors.Is(serr, os.ErrNotExist) {
		return true, nil
	}

	return false, nil
}

// Install makes the bridge's chains and the rules that reach them, in every table. Idempotent.
// On any failure it removes what it made, so the host is left either guarded or exactly as it
// was - never with half a guard.
func (g *Guard) Install(ctx context.Context, a Bridge) error {
	return g.locked(ctx, func() error { return g.install(ctx, a) })
}

// locked runs fn holding the in-process mutex and, when set, the cross-process Lock.
func (g *Guard) locked(ctx context.Context, fn func() error) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.Lock != nil {
		unlock, err := g.Lock(ctx)
		if err != nil {
			return fmt.Errorf("taking the egress guard lock: %w", err)
		}

		defer unlock()
	}

	return fn()
}

func (g *Guard) install(ctx context.Context, a Bridge) error {
	chain := a.Chain()
	if chain == "" {
		return fmt.Errorf("no chain name for gateway %q: only an IPv4 gateway can be guarded", a.Gateway())
	}

	a = g.keepDoor(ctx, a)
	shares := g.shares(a)

	// A chain of this name that is not whole and names another gateway is somebody else's (or a
	// bug's): rebuilding it would flush rules that belong to a different bridge. Looked at before
	// anything is made, so the refusal leaves the host exactly as it was.
	for _, s := range shares {
		if g.ipt(ctx, s.table, "-n", "-L", chain) == nil && !g.holds(ctx, s, chain) {
			if other := g.foreignGateway(ctx, s, chain, a.Gateway()); other != "" {
				return fmt.Errorf("chain %s already exists and its rules name %s, not %s: not rewriting "+
					"another bridge's chain. Inspect it with `iptables -S %s`; remove it with "+
					"`iptables -F %s && iptables -X %s` if it is stale", chain, other, a.Gateway(), chain, chain, chain)
			}
		}
	}

	// A chain something already jumps to is live: it is never flushed (an empty chain returns
	// everything), and a failure below leaves what stands rather than releasing it.
	used := make([]bool, len(shares))
	live := false

	for i, s := range shares {
		u, err := g.referenced(ctx, s.table, chain)
		if err != nil {
			return err
		}

		used[i], live = u, live || u
	}

	undo := func(err error) error {
		if live {
			return err
		}

		return errors.Join(err, g.release(ctx, a))
	}

	// Every chain filled before anything jumps to one: a jump to a chain still being written
	// would be a moment with the rules half there.
	for i, s := range shares {
		if err := g.ipt(ctx, s.table, "-N", chain); err != nil {
			if errors.Is(err, ErrNoFirewall) {
				return err
			}

			// Left by a bridge deleted without sbx, or standing: reuse the name.
			if lerr := g.ipt(ctx, s.table, "-n", "-L", chain); lerr != nil {
				return undo(err)
			}

			// Already whole - a repair after a hook went missing: left alone.
			if g.holds(ctx, s, chain) {
				continue
			}

			if used[i] {
				if err := g.replace(ctx, s, chain); err != nil {
					return err
				}

				continue
			}
		}

		if err := g.ipt(ctx, s.table, "-F", chain); err != nil {
			return undo(err)
		}

		for _, r := range s.rules {
			if err := g.ipt(ctx, s.table, append([]string{"-A", chain}, r...)...); err != nil {
				return undo(err)
			}
		}
	}

	for _, s := range shares {
		for _, h := range s.hooks {
			if g.ipt(ctx, s.table, append([]string{"-C"}, h...)...) == nil {
				continue
			}

			if err := g.ipt(ctx, s.table, append([]string{"-I", h[0], "1"}, h[1:]...)...); err != nil {
				return undo(err)
			}
		}
	}

	return nil
}

// replace rewrites a chain that traffic is going through, without a moment when it lets more
// through than before or after. The final DROP goes in first, above the old rules, so the chain
// is closed; the others then go in above it from the top down, so every state an interrupted
// rewrite can leave is the new chain's own first rules followed by a DROP. The old rules below
// are unreachable, and deleted.
func (g *Guard) replace(ctx context.Context, s share, chain string) error {
	insert := func(at int, rule []string) error {
		return g.ipt(ctx, s.table, append([]string{"-I", chain, strconv.Itoa(at)}, rule...)...)
	}

	last := len(s.rules) - 1
	if err := insert(1, s.rules[last]); err != nil {
		return err
	}

	for i, r := range s.rules[:last] {
		if err := insert(i+1, r); err != nil {
			return err
		}
	}

	below := strconv.Itoa(len(s.rules) + 1)

	for range 64 {
		if g.ipt(ctx, s.table, "-D", chain, below) != nil {
			break // no rule left there
		}
	}

	return nil
}

// keepDoor is a with the door kept that its chains already have: another service's filter, see
// EgressBridge.NoDoor. A bridge that was just made (Fresh) inherits none, unless its interface is
// already hooked: rules are hooked only once written, so another process guarded this new network.
func (g *Guard) keepDoor(ctx context.Context, a Bridge) Bridge {
	if e, ok := a.(EgressBridge); ok && e.NoDoor && (!e.Fresh || g.hooked(ctx, e)) && g.hasDoor(ctx, e) {
		e.NoDoor = false
		return e
	}

	return a
}

// hooked reports whether anything already sends a's interface to its chain.
func (g *Guard) hooked(ctx context.Context, a Bridge) bool {
	for _, s := range g.shares(a) {
		for _, h := range s.hooks {
			if g.ipt(ctx, s.table, append([]string{"-C"}, h...)...) == nil {
				return true
			}
		}
	}

	return false
}

// hasDoor reports whether a's chains already let the guests reach the filter's port.
func (g *Guard) hasDoor(ctx context.Context, a EgressBridge) bool {
	a.NoDoor = false

	for _, s := range g.shares(a) {
		for _, r := range s.rules {
			if slices.Contains(r, "--dport") && g.ipt(ctx, s.table, append([]string{"-C", a.Chain()}, r...)...) == nil {
				return true
			}
		}
	}

	return false
}

// Release removes the bridge's rules and chains from every table. Idempotent: a bridge that
// never had them, or whose rules were already removed, is success.
func (g *Guard) Release(ctx context.Context, a Bridge) error {
	return g.locked(ctx, func() error { return g.release(ctx, a) })
}

func (g *Guard) release(ctx context.Context, a Bridge) error {
	chain := a.Chain()
	if chain == "" {
		return nil // never installed under no name
	}

	var errs []error

	for _, s := range g.shares(a) {
		for _, h := range s.hooks {
			// Every copy, in case two processes inserted one each.
			for range 16 {
				if err := g.ipt(ctx, s.table, append([]string{"-D"}, h...)...); err != nil {
					if errors.Is(err, ErrNoFirewall) {
						return nil // nothing could ever have been installed
					}

					break
				}
			}
		}

		if g.ipt(ctx, s.table, "-n", "-L", chain) != nil {
			continue // no chain: nothing to remove
		}

		// The chain is named by the gateway and the hooks above by the interface, so a sandbox
		// recreated on the same /24 under a new bridge has hooks of its own to this very chain.
		// Flushing it would leave those hooks jumping to an empty chain, which RETURNs everything:
		// the host open to a live bridge. Only a chain nothing jumps to is flushed.
		used, err := g.referenced(ctx, s.table, chain)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		if used {
			continue
		}

		if err := g.ipt(ctx, s.table, "-F", chain); err != nil {
			errs = append(errs, err)
			continue
		}

		if err := g.ipt(ctx, s.table, "-X", chain); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// referenced reports whether any rule of the table, other than the chain's own, jumps to chain.
// It reads `iptables -S` of the whole table, not of one built-in chain: a hook another tool moved
// to a chain of its own is still a reference. A listing that cannot be read is an error, never "no".
func (g *Guard) referenced(ctx context.Context, table, chain string) (bool, error) {
	args := []string{"-S"}
	if table != "" {
		args = []string{"-t", table, "-S"}
	}

	out, err := g.Run(ctx, args...)
	if err != nil {
		return false, fmt.Errorf("looking for rules that jump to %s: %w", chain, err)
	}

	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "-A" || f[1] == chain {
			continue
		}

		for i := 0; i+1 < len(f); i++ {
			if (f[i] == "-j" || f[i] == "-g") && f[i+1] == chain {
				return true, nil
			}
		}
	}

	return false, nil
}

// Available is nil where Install can run: iptables was found.
func Available() error {
	_, err := findIptables()

	return err
}

// foreignGateway is the first destination (-d) the chain's rules name that is not gw, or "". A
// destination with a prefix length other than /32 is a subnet rule (the bridge's peers), not a
// gateway.
func (g *Guard) foreignGateway(ctx context.Context, s share, chain, gw string) string {
	args := []string{"-S", chain}
	if s.table != "" {
		args = append([]string{"-t", s.table}, args...)
	}

	out, err := g.Run(ctx, args...)
	if err != nil {
		return ""
	}

	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		for i := 0; i+1 < len(f); i++ {
			if f[i] != "-d" {
				continue
			}

			d := strings.TrimSuffix(f[i+1], "/32")
			if !strings.Contains(d, "/") && d != gw {
				return d
			}
		}
	}

	return ""
}

// holds reports whether chain in s's table is exactly what s gives it.
func (g *Guard) holds(ctx context.Context, s share, chain string) bool {
	ok, err := g.chainWhole(ctx, s, chain)

	return ok && err == nil
}

// chainWhole reports whether chain has s's rules, those only, and in s's order: an interrupted
// replace leaves every rule present with a DROP above the ones that let traffic by, or old rules
// below the new. The only error is ErrNoFirewall; anything else that cannot be read is not whole.
func (g *Guard) chainWhole(ctx context.Context, s share, chain string) (bool, error) {
	for _, r := range s.rules {
		if err := g.ipt(ctx, s.table, append([]string{"-C", chain}, r...)...); err != nil {
			if errors.Is(err, ErrNoFirewall) {
				return false, err
			}

			return false, nil
		}
	}

	args := []string{"-S", chain}
	if s.table != "" {
		args = append([]string{"-t", s.table}, args...)
	}

	out, err := g.Run(ctx, args...)
	if err != nil {
		if errors.Is(err, ErrNoFirewall) {
			return false, err
		}

		return false, nil
	}

	n := 0

	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "-A" || f[1] != chain {
			continue
		}

		if n >= len(s.rules) || ruleKey(f[2:]) != ruleKey(s.rules[n]) {
			return false, nil
		}

		n++
	}

	return n == len(s.rules), nil
}

// ruleKey is a rule in a form that is the same as written and as "iptables -S" prints it back:
// -S reorders options, adds "-m tcp" and "/32", and sorts the conntrack states its own way.
func ruleKey(rule []string) string {
	var opts []string

	not := ""

	for i := 0; i < len(rule); i++ {
		if rule[i] == "!" {
			not = "!"
			continue
		}

		flag, v := rule[i], ""
		if i+1 < len(rule) {
			v = rule[i+1]
			i++
		}

		switch flag {
		case "-m":
			not = ""
			continue
		case "-s", "-d":
			v = strings.TrimSuffix(v, "/32")
		case "--ctstate":
			states := strings.Split(v, ",")
			slices.Sort(states)
			v = strings.Join(states, ",")
		}

		opts = append(opts, not+flag+" "+v)
		not = ""
	}

	slices.Sort(opts)

	return strings.Join(opts, "|")
}

// Ensure puts back a guard something removed while its bridge stood - a `iptables -F`, a
// firewall reload, a docker restart that flushed mangle - and is otherwise a handful of `-C`
// checks and no write. Called on every wake and every daemon reconcile, so a rule flushed by hand
// is gone for one refresh interval at most, not until the sandbox is recreated.
//
// It checks each hook, and that each chain holds its rules and no others, in order: a rule missing
// from a chain made by an older sbx is put back, and a chain an interrupted rewrite left in the
// wrong order is rewritten. And the IPv6 half: the bridge's disable_ipv6, which
// a sysctl reload or a network manager can set back to 0, is read and - if it is not 1 - written
// and read back. Either half that cannot be put back is an error; a microVM's caller refuses the
// VM on it.
func (g *Guard) Ensure(ctx context.Context, a Bridge) (repaired bool, err error) {
	err = g.locked(ctx, func() error {
		repaired, err = g.ensure(ctx, a)
		return err
	})

	return repaired, err
}

func (g *Guard) ensure(ctx context.Context, a Bridge) (repaired bool, err error) {
	tables, err := g.tablesWhole(ctx, a)
	if err != nil {
		return false, err
	}

	v6off, _ := g.IPv6Off(a) // unreadable is not off: NoIPv6 below says why
	if tables && v6off {
		return false, nil
	}

	var errs []error

	if !v6off {
		if err := g.NoIPv6(a); err != nil {
			errs = append(errs, fmt.Errorf("%w on %s: %w", ErrIPv6On, a.Bridge(), err))

			// A microVM is refused on it, so nothing more is written for it. A docker
			// bridge's containers are running either way: its IPv4 half is still repaired.
			if a.Unrouted() {
				return true, errors.Join(errs...)
			}
		}
	}

	if !tables {
		errs = append(errs, g.install(ctx, a))
	}

	return true, errors.Join(errs...)
}

// Whole reports whether a's guard is in place, by the checks Ensure makes, and writes nothing:
// what `sbx doctor` asks.
func (g *Guard) Whole(ctx context.Context, a Bridge) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.whole(ctx, a)
}

func (g *Guard) whole(ctx context.Context, a Bridge) (bool, error) {
	tables, err := g.tablesWhole(ctx, a)
	if err != nil || !tables {
		return false, err
	}

	return g.IPv6Off(a)
}

// tablesWhole is the iptables half of whole.
func (g *Guard) tablesWhole(ctx context.Context, a Bridge) (bool, error) {
	a = g.keepDoor(ctx, a)
	chain := a.Chain()

	for _, s := range g.shares(a) {
		if ok, err := g.chainWhole(ctx, s, chain); !ok || err != nil {
			return false, err
		}

		for _, h := range s.hooks {
			if err := g.ipt(ctx, s.table, append([]string{"-C"}, h...)...); err != nil {
				if errors.Is(err, ErrNoFirewall) {
					return false, err
				}

				return false, nil
			}
		}
	}

	return true, nil
}

// GuardCount is how many of this host's microVM bridges have their guard in place.
type GuardCount struct {
	Guarded, Total int
	Unguarded      []string // the bridges that do not
	IPv6On         []string // of those, the ones whose IPv6 is not disabled
}

// CountGuards checks every sbxfc<slot> bridge on this host (BridgeSlots) with Whole.
func CountGuards(ctx context.Context, g *Guard, slots []int) (GuardCount, error) {
	var c GuardCount

	for _, s := range slots {
		a := Addr{Slot: s}
		if a.Valid() != nil {
			continue
		}

		c.Total++

		ok, err := g.Whole(ctx, a)
		if err != nil {
			return c, err
		}

		if ok {
			c.Guarded++
		} else {
			c.Unguarded = append(c.Unguarded, a.Bridge())

			if off, _ := g.IPv6Off(a); !off {
				c.IPv6On = append(c.IPv6On, a.Bridge())
			}
		}
	}

	return c, nil
}

// BridgeSlots are the slots of the sbxfc<slot> bridges on this host, from its interface names.
func BridgeSlots() []int {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var out []int

	for _, i := range ifs {
		if n, ok := strings.CutPrefix(i.Name, "sbxfc"); ok {
			if s, err := strconv.Atoi(n); err == nil && strconv.Itoa(s) == n {
				out = append(out, s)
			}
		}
	}

	return out
}
