package daemon

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aryanmehrotra/sbx/internal/credvault"
	"github.com/aryanmehrotra/sbx/internal/egress"
	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/logs"
	"github.com/aryanmehrotra/sbx/internal/provider"
)

// egressProxy is one running egress.Filter: the listener on a sandbox's bridge gateway, the
// filter behind it, and what it was started for - so a live change can be applied to it in
// place, and a sandbox that went away can be told apart from one whose policy changed.
type egressProxy struct {
	sandbox string
	ln      net.Listener
	filter  *egress.Filter

	// vault is this sandbox's credential vault, opened beside the filter and destroyed with it.
	// Only a filter the daemon hosts gets one: the vault holds a certificate authority's private
	// key, and a container filter would hold it in a container on the sandbox's own bridge
	// (internal/credvault). So the custody rule is enforced by where vaults are made rather than
	// by a check somewhere that could be forgotten.
	vault *credvault.Vault

	// declared is the policy the sandbox's spec gives it, and savedAt the modification time of
	// the live copy last read from disk - how watchEgress notices a change the CLI made.
	declared egress.Policy
	savedAt  time.Time

	// lastTouch is when this proxy last stamped its sandbox awake, as UnixNano.
	//
	// Stamping walks the unit map under the daemon lock, and a streaming response calls it
	// once per 32 KiB chunk - so it is throttled to once a second per gateway. Idle windows
	// are minutes, which makes a second finer granularity than the decision ever needs, and
	// it keeps a busy download off the lock the wake path also takes.
	lastTouch atomic.Int64

	// guardWanted is true for a docker egress bridge whose filter this daemon hosts (a microVM's
	// bridge is guarded by the firecracker provider). guard is what is installed - nil until an
	// install succeeds, so a failed one is retried (guardDecision) - and guardChecked when the
	// last install or Ensure was started.
	guardWanted  bool
	guard        fc.Bridge
	guardChecked time.Time
}

// Egress is the daemon's egress policy API. Writes through it reach the filters this daemon
// hosts at once, and container filters over their control endpoint.
func (d *daemon) Egress() *EgressControl { return d.egressControl() }

// Credentials is the credential vaults of the filters this daemon hosts, for the OpenSandbox
// Credential Vault API to serve. Built on first use, like egressControl, so a daemon constructed
// as a literal gets one too.
func (d *daemon) Credentials() *credvault.Registry {
	d.credvaultOnce.Do(func() { d.credvaults = credvault.NewRegistry() })

	return d.credvaults
}

func (d *daemon) egressControl() *EgressControl {
	d.egressOnce.Do(func() {
		d.egressCtl = NewEgressControl(d.provider, d.egressDir)
		d.egressCtl.apply = d.applyEgress
	})

	return d.egressCtl
}

// applyEgress swaps the policy of the filter this daemon hosts on gw, if it hosts one.
func (d *daemon) applyEgress(gw string, p egress.Policy) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	proxy, ok := d.egress[gw]
	if !ok {
		return false
	}

	if err := proxy.filter.SetPolicy(p); err != nil {
		logs.Default.Warn(proxy.sandbox, "", "egress policy refused: %v", err)
		return false
	}

	logs.Default.Info(proxy.sandbox, "", "egress policy changed live: %s (%s)", p.Mode(), p.Hash())

	return true
}

// effectivePolicy is what a hosted filter for sandbox should enforce: the live policy saved on
// this host if there is one made against the same declaration, else the declaration.
func (d *daemon) effectivePolicy(sandbox string, declared egress.Policy) (egress.Policy, time.Time) {
	c := d.egressControl()

	path, err := c.path(sandbox)
	if err != nil {
		return declared, time.Time{}
	}

	st, err := os.Stat(path)
	if err != nil {
		return declared, time.Time{}
	}

	if s, ok := c.load(sandbox); ok && s.Declared == declared.Hash() {
		return s.Policy, st.ModTime()
	}

	return declared, st.ModTime()
}

// reconcileEgress keeps exactly one filtering proxy running per sandbox that is filtered and
// whose filter this machine can host, bound to that sandbox's no-NAT bridge gateway - the one
// address a container on the bridge can reach, and the only way out, since the bridge denies the
// direct route. Started when the sandbox appears, stopped when it is gone. A changed policy is
// applied to the running filter in place, never by restarting it: a restart would drop every
// tunnel open through it, and "change the policy without recreating anything" is the point.
//
// It is off the wake path: a sandbox with no filter gets none of this, and the proxy runs on its
// own listener, never touching the byte-splice the wake numbers are measured on.
func (d *daemon) reconcileEgress(found []provider.Unit) {
	type want struct {
		sandbox string
		bridge  string // an sbx-owned bridge (a microVM's), or ""
		units   []provider.Unit
	}

	wants := map[string]*want{} // gateway -> the filtered units behind it

	for _, u := range found {
		if u.EgressGateway == "" {
			continue
		}

		// A container already holds this gateway's filter, because this machine could not.
		// Binding it here would fail every tick and log a warning for a sandbox that is in
		// fact correctly filtered - and on the one machine where the bind DID succeed, it
		// would put a second filter in front of the first.
		if u.EgressStat != "" {
			continue
		}

		w := wants[u.EgressGateway]
		if w == nil {
			w = &want{sandbox: u.Sandbox, bridge: u.EgressBridge}
			wants[u.EgressGateway] = w
		}

		w.units = append(w.units, u)
	}

	type desired struct {
		sandbox  string
		bridge   string
		declared egress.Policy
		policy   egress.Policy
		savedAt  time.Time
		ports    []egress.PortGrant
	}

	next := map[string]desired{}

	for gw, w := range wants {
		declared := provider.DeclaredPolicy(w.units)
		p, at := d.effectivePolicy(w.sandbox, declared)

		var allow []string
		for _, u := range w.units {
			allow = append(allow, u.EgressAllow...)
		}

		next[gw] = desired{sandbox: w.sandbox, bridge: w.bridge, declared: declared, policy: p, savedAt: at,
			ports: egress.PortGrantsFromAllowList(allow)}
	}

	// Guard work shells out to iptables, so it is queued here and run after the lock is released
	// (deferred before the lock, so it runs after the unlock): the wake path takes the same lock.
	var guardOps []func()

	// Once per daemon, before the first reconcile's own installs: chains left by bridges that went
	// while no daemon was watching.
	d.egressSweepOnce.Do(func() { guardOps = append(guardOps, d.sweepOrphanEgressGuards) })

	defer func() {
		for _, op := range guardOps {
			op()
		}
	}()

	d.mu.Lock()
	defer d.mu.Unlock()

	for gw, p := range d.egress {
		want, ok := next[gw]

		// Gone, or the gateway now belongs to a different sandbox: that is a new filter, not a
		// policy change, and the old one must not keep serving under the new name.
		if !ok || want.sandbox != p.sandbox {
			_ = p.ln.Close()
			delete(d.egress, gw)

			// The key dies with the filter, and this is also where a recreated sandbox is told
			// apart from the one that held the gateway before it: closing by the OLD proxy's
			// sandbox name is what stops a new sandbox inheriting a stranger's credentials.
			d.Credentials().Close(p.sandbox)

			if p.guard != nil {
				b, sandbox := p.guard, p.sandbox
				guardOps = append(guardOps, func() { d.releaseEgressGuard(sandbox, b) })
			}

			continue
		}

		p.declared, p.savedAt = want.declared, want.savedAt

		// Grants are the declaration's. A sandbox recreated under the same name with a different
		// port list keeps its gateway, and so this filter, which must not keep the old ports.
		p.filter.SetPorts(want.ports)

		if p.filter.Policy().Hash() != want.policy.Hash() {
			if err := p.filter.SetPolicy(want.policy); err == nil {
				logs.Default.Info(p.sandbox, "", "egress policy now %s (%s)", want.policy.Mode(), want.policy.Hash())
			}
		}

		switch guardDecision(p.guardWanted, p.guard != nil, p.guardChecked, time.Now()) {
		case guardEnsure:
			p.guardChecked = time.Now()
			b, sandbox, proxy, gateway := p.guard, p.sandbox, p, gw
			guardOps = append(guardOps, func() { d.setGuard(gateway, proxy, d.ensureEgressGuard(sandbox, b)) })
		case guardInstall:
			p.guardChecked = time.Now()
			sandbox, proxy, gateway := p.sandbox, p, gw
			guardOps = append(guardOps, func() {
				if b, ok := d.installEgressGuard(sandbox, gateway); ok {
					d.setGuard(gateway, proxy, b)
				}
			})
		}
	}

	// Start the ones that should be running and are not.
	for gw, want := range next {
		if _, ok := d.egress[gw]; ok {
			continue
		}

		port := d.egressPort
		if port == 0 {
			port = provider.EgressProxyPort
		}

		addr := net.JoinHostPort(gw, strconv.Itoa(port))

		listen := net.Listen
		if want.bridge != "" {
			listen = func(_, a string) (net.Listener, error) { return listenFree(a) }
		}

		ln, err := listen("tcp", addr)
		if err != nil {
			logs.Default.Warn("", "", "egress filter could not bind %s: %v", addr, err)
			continue
		}

		filter := egress.NewPolicy(want.policy)
		filter.SetPorts(want.ports)
		filter.OnActivity = func() { d.touchEgress(gw) }

		// The vault is opened beside the filter, and reached through the filter's one interface
		// field, the way OnActivity and Refuse are set here. The policy it checks bindings
		// against is read off the filter itself rather than through the daemon, so a write to
		// the vault never waits on the lock this loop holds.
		vault := d.Credentials().Open(want.sandbox, func() (egress.Policy, bool) {
			return filter.Policy(), true
		})
		filter.Credentials = vault

		// On an sbx-owned bridge the filter runs on the host its guests are kept off, so it
		// must not carry them back onto it: not to the gateway's other ports, not to the host's
		// other addresses, not to another sandbox's guests (DECISIONS.md, "A microVM's only
		// door is its filter, and the host behind it is closed").
		//
		// Any filter hosted here is on the host, so its loopback and link-local (cloud metadata)
		// are the host's: refused whatever the sandbox's own policy allows, because that policy is
		// written by the sandbox's caller and the filter dials as this daemon.
		//
		// A docker sandbox's filter gets the microVM's rule too, with its own block as the plan:
		// private ranges and every subnet this host is on (its VPC, docker0) are refused unless the
		// operator widens them. Measured 2026-12-21 (sbx v0.18.0, docker 29, Ubuntu 22.04): with
		// only HostLocal, an allowed name that resolved to the VM's own private address
		// (172-31-0-123.sslip.io under an allowed *.sslip.io) was dialled and answered.
		filter.Refuse = hostedRefuse(want.bridge, d.vmWiden)

		// Served through the vault's interception rather than the filter directly: a CONNECT to a
		// destination a binding covers is terminated here so the request inside it can be read and
		// have its credentials added, and every other request - which is all of them on a sandbox
		// with no vault - goes to the filter untouched. The termination cannot live in the filter
		// itself, because that package is compiled into the container filter and must hold no key.
		srv := &http.Server{Handler: credvault.Intercept(filter, vault)}
		go func() { _ = srv.Serve(ln) }()

		proxy := &egressProxy{sandbox: want.sandbox, ln: ln, filter: filter, vault: vault,
			declared: want.declared, savedAt: want.savedAt}
		d.egress[gw] = proxy

		// The host half of the door, for a docker bridge. A microVM's bridge (want.bridge) is
		// guarded by the firecracker provider before it is up. The docker provider installs it too,
		// when it makes the bridge and before a container is on it; this is the second layer, for a
		// bridge made by an older sbx or whose rules were flushed, and it is retried every
		// egressGuardCheckEvery until it is in place (guardDecision).
		if want.bridge == "" {
			proxy.guardWanted, proxy.guardChecked = true, time.Now()
			sandbox, gateway := want.sandbox, gw
			guardOps = append(guardOps, func() {
				if b, ok := d.installEgressGuard(sandbox, gateway); ok {
					d.setGuard(gateway, proxy, b)
				}
			})
		}
		logs.Default.Info(want.sandbox, "", "egress filter on %s: %s (%s)", addr, want.policy.Mode(), want.policy.Hash())
	}
}

// setGuard records the guard installed for gw's proxy. A filter that went while the guard was
// made leaves a guard nobody will release, so it is released here.
func (d *daemon) setGuard(gw string, proxy *egressProxy, b fc.Bridge) {
	d.mu.Lock()

	if cur, live := d.egress[gw]; live && cur == proxy {
		proxy.guard = b
		d.mu.Unlock()

		return
	}

	sandbox := proxy.sandbox
	d.mu.Unlock()

	d.releaseEgressGuard(sandbox, b)
}

// watchEgress applies a live policy written by another process - `sbx egress` - to the filters
// this daemon hosts, within a second rather than on the next discovery tick. One stat per hosted
// filter per second: nothing, next to what the filter itself costs.
func (d *daemon) watchEgress(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		d.mu.Lock()
		type check struct {
			sandbox  string
			declared egress.Policy
			savedAt  time.Time
		}

		var checks []check

		for _, p := range d.egress {
			checks = append(checks, check{p.sandbox, p.declared, p.savedAt})
		}
		d.mu.Unlock()

		for _, c := range checks {
			if _, at := d.effectivePolicy(c.sandbox, c.declared); !at.Equal(c.savedAt) {
				d.refreshHosted(c.sandbox)
			}
		}
	}
}

// refreshHosted re-reads a hosted sandbox's policy and applies it if it changed.
func (d *daemon) refreshHosted(sandbox string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	for _, p := range d.egress {
		if p.sandbox != sandbox {
			continue
		}

		want, at := d.effectivePolicy(sandbox, p.declared)
		p.savedAt = at

		if p.filter.Policy().Hash() != want.Hash() && p.filter.SetPolicy(want) == nil {
			logs.Default.Info(sandbox, "", "egress policy changed live: %s (%s)", want.Mode(), want.Hash())
		}
	}
}

// syncEgress pushes saved live policies to container filters that have drifted from them. Only
// sandboxes with a saved policy are asked, so a machine where nobody has changed a policy live
// pays nothing for this.
func (d *daemon) syncEgress(ctx context.Context, found []provider.Unit) {
	seen := map[string]bool{}

	for _, u := range found {
		if u.EgressStat == "" || seen[u.Sandbox] {
			continue
		}

		seen[u.Sandbox] = true

		if _, ok := d.egressControl().load(u.Sandbox); !ok {
			continue
		}

		if err := d.egressControl().Sync(ctx, u.Sandbox); err != nil {
			logs.Default.Debug(u.Sandbox, "", "egress policy sync: %v", err)
		}
	}
}

// due reports whether enough time has passed to walk the unit map again, and claims the slot if
// so. The CAS is what makes two concurrent streams cost one walk rather than two.
func (p *egressProxy) due(now int64) bool {
	last := p.lastTouch.Load()
	if now-last < int64(time.Second) {
		return false
	}

	return p.lastTouch.CompareAndSwap(last, now)
}

// touchEgress stamps every unit behind a gateway as active, because something inside the
// sandbox just talked to the outside world through the filter.
//
// This is the idle signal for the box that nothing dials. A sandbox running an agent takes no
// inbound connection - it reads files, compiles, and calls an API - so on the inbound bytes sbx
// measures it looks idle from the moment it starts working, and the only setting that kept it
// alive was idle: "never", which holds its memory for as long as the sandbox exists. An
// allow-listed box's API calls come through code sbx already owns, so they can be counted.
//
// Every unit on the gateway is stamped, not just one: the gateway is the sandbox's bridge, the
// allow-list is the union of its services', and there is nothing in an HTTP CONNECT that says
// which container opened it.
func (d *daemon) touchEgress(gw string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	// The throttle belongs to the in-process filter, which calls this once per copied chunk.
	// A gateway with no proxy here is one whose filter is a CONTAINER: its activity arrives by
	// scrape, already at most once a refresh tick, and looking for a throttle that was never
	// created would drop the stamp entirely. That is not hypothetical - it is what this did,
	// and a box calling out every five seconds slept anyway, because the lookup failed before
	// the walk was ever reached.
	if p, ok := d.egress[gw]; ok && !p.due(time.Now().UnixNano()) {
		return
	}

	d.stampGateway(gw)
}

// stampGateway marks every unit behind a gateway as active. Callers hold d.mu.
func (d *daemon) stampGateway(gw string) {
	for _, u := range d.units {
		if u.egressGateway == gw {
			u.touch()
		}
	}
}

// parseCIDRs reads a comma-separated list of CIDRs; empty is none.
func parseCIDRs(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix

	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}

		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, fmt.Errorf("%q is not a CIDR (e.g. 10.20.0.0/16)", f)
		}

		out = append(out, p.Masked())
	}

	return out, nil
}
