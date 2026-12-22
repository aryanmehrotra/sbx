package daemon

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aryanmehrotra/sbx/internal/logs"
	"github.com/aryanmehrotra/sbx/internal/provider"
)

func trackedDaemon(t *testing.T, i *ipt, ifaces map[string]string) *daemon {
	t.Helper()

	return &daemon{egressGuard: testGuard(i, ifaces), egressDir: t.TempDir()}
}

func (i *ipt) has(part string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()

	return slices.ContainsFunc(i.cmds, func(c string) bool { return strings.Contains(c, part) })
}

func (i *ipt) reset() {
	i.mu.Lock()
	defer i.mu.Unlock()

	i.cmds = nil
}

// A recreate (rm, then run) and a handover to "serve --only" both take a unit out of a discovery
// pass while its bridge is up. The guard stays until the bridge itself is gone.
func TestTheGuardOutlivesAUnitMissingFromDiscovery(t *testing.T) {
	const gw, chain = "198.18.4.1", "SBX-EG198-18-4-1"

	i := &ipt{}
	ifaces := map[string]string{gw: "br-up"}
	d := trackedDaemon(t, i, ifaces)

	d.reconcileEgress([]provider.Unit{{Sandbox: "sb", Service: "a", EgressGateway: gw}})

	if !i.has("-I INPUT 1 -i br-up -j " + chain) {
		t.Fatalf("not guarded: %q", i.cmds)
	}

	i.reset()

	for _, units := range [][]provider.Unit{nil, {{Sandbox: "renamed", Service: "a", EgressGateway: "198.18.5.1"}}} {
		d.reconcileEgress(units)
	}

	if i.has("-D INPUT -i br-up") || i.has("-F "+chain) || i.has("-X "+chain) {
		t.Fatalf("the guard of a standing bridge was released: %q", i.cmds)
	}

	delete(ifaces, gw)
	d.reconcileEgress(nil)

	if !i.has("-D INPUT -i br-up -j "+chain) || !i.has("-X "+chain) {
		t.Fatalf("the gone bridge's guard was not released: %q", i.cmds)
	}

	if _, ok := d.guards[gw]; ok {
		t.Fatal("a gone bridge is still tracked")
	}
}

func TestADenyBridgeIsGuardedWithNoPortAndGetsOneWhenAFilteredServiceJoins(t *testing.T) {
	const gw = "198.18.4.1"

	i := &ipt{}
	d := trackedDaemon(t, i, map[string]string{gw: "br-deny"})
	deny := provider.Unit{Sandbox: "sb", Service: "a", EgressDenyGateway: gw}

	d.reconcileEgress([]provider.Unit{deny})

	if !i.has("-I INPUT 1 -i br-deny") || i.has("-A SBX-EG198-18-4-1 -p tcp") {
		t.Fatalf("a deny bridge: %q", i.cmds)
	}

	if len(d.egress) != 0 {
		t.Fatal("a filter was started for a deny service")
	}

	i.reset()
	d.reconcileEgress([]provider.Unit{deny, {Sandbox: "sb", Service: "b", EgressGateway: gw}})

	if !i.has("--dport 20999 -j ACCEPT") || !i.has("-A SBX-EG198-18-4-1 -p tcp -d 198.18.4.1 --dport 20999") {
		t.Fatalf("the filtered service got no door: %q", i.cmds)
	}
}

// A gateway no interface holds is inside docker's VM: a deny service's is not warned about.
func TestADenyBridgeInsideDockersVMIsSilent(t *testing.T) {
	var buf strings.Builder

	prev := logs.Default.SetOutput(&buf)
	defer logs.Default.SetOutput(prev)

	i := &ipt{}
	d := trackedDaemon(t, i, nil)
	d.reconcileEgress([]provider.Unit{{Sandbox: "sb", Service: "a", EgressDenyGateway: "198.18.4.1"}})

	if strings.Contains(buf.String(), "egress guard:") {
		t.Fatalf("warned:\n%s", buf.String())
	}
}

func TestOrphanChainsAreSweptAgainAndAgain(t *testing.T) {
	i := &ipt{}
	d := trackedDaemon(t, i, nil)

	d.reconcileEgress(nil)

	if !i.has("-t mangle -S") {
		t.Fatalf("no sweep on the first pass: %q", i.cmds)
	}

	i.reset()
	d.reconcileEgress(nil)

	if len(i.cmds) != 0 {
		t.Fatalf("swept again within the interval: %q", i.cmds)
	}

	d.egressSwept = time.Now().Add(-egressGuardCheckEvery)
	d.reconcileEgress(nil)

	if !i.has("-t mangle -S") {
		t.Fatalf("not swept a second time: %q", i.cmds)
	}
}

func TestAHostedFilterServesOnlyItsOwnBridge(t *testing.T) {
	served := 0
	h := onlyFromBridge("198.18.4.1", "sb", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served++ }))

	for addr, ok := range map[string]bool{
		"198.18.4.2:5000":          true,
		"[::ffff:198.18.4.3]:5000": true,
		"198.18.5.2:5000":          false, // another sandbox's bridge
		"172.17.0.2:5000":          false, // docker0
		"127.0.0.1:5000":           false,
		"[fe80::1%br-x]:5000":      false,
		"":                         false,
	} {
		served = 0
		r := httptest.NewRequest(http.MethodConnect, "http://placeholder", nil)
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		if (served == 1) != ok || (!ok && w.Code != http.StatusForbidden) {
			t.Errorf("%q: served %d, status %d; want served=%v", addr, served, w.Code, ok)
		}
	}
}

// A typo must warn and fail closed.
func TestAnInvalidFirewallSettingStillGuards(t *testing.T) {
	var buf strings.Builder

	prev := logs.Default.SetOutput(&buf)
	defer logs.Default.SetOutput(prev)

	t.Setenv("SBX_FC_FIREWALL", "unmanged")

	d := &daemon{}
	if d.guardForEgress() == nil {
		t.Fatal("a mistyped SBX_FC_FIREWALL turned the guard off")
	}

	if !strings.Contains(buf.String(), "unmanged") {
		t.Fatalf("no warning:\n%s", buf.String())
	}
}
