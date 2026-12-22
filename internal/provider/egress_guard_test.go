package provider

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aryanmehrotra/sbx/internal/fc"
)

// The guard is written when the bridge is made, before a container is on it, for a gateway sbx
// owns; a gateway that is not sbx's gets no rule, only a warning.
func TestInstallEgressBridgeGuardWritesRulesForSbxsBridgeAndRefusesOthers(t *testing.T) {
	var cmds []string

	g := &fc.Guard{Port: EgressProxyPort, ProcSys: "/nonexistent/sbx-test",
		Iface: func(string) (string, error) { return "br-test", nil },
		Run: func(_ context.Context, args ...string) (string, error) {
			cmds = append(cmds, strings.Join(args, " "))
			if args[0] == "-C" || (len(args) > 1 && args[1] == "mangle" && args[2] == "-C") {
				return "", errors.New("missing")
			}

			return "", nil
		}}

	var warned []string

	warn := func(m string) { warned = append(warned, m) }

	installEgressBridgeGuard(g, "198.18.9.1", true, false, warn)

	if all := strings.Join(cmds, "\n"); !strings.Contains(all, "-I INPUT 1 -i br-test -j SBX-EG198-18-9-1") ||
		!strings.Contains(all, "-t mangle -I PREROUTING 1 -i br-test -j SBX-EG198-18-9-1") {
		t.Fatalf("the bridge was not hooked:\n%s", all)
	}

	if len(warned) != 0 {
		t.Fatalf("warned on a good install: %q", warned)
	}

	cmds = nil

	installEgressBridgeGuard(g, "172.17.0.1", true, false, warn)

	if len(cmds) != 0 || len(warned) != 1 {
		t.Fatalf("a gateway outside sbx's block: commands %q, warnings %q", cmds, warned)
	}
}

// An install that fails warns and does not panic or refuse the create.
func TestInstallEgressBridgeGuardWarnsWhenIptablesFails(t *testing.T) {
	g := &fc.Guard{Port: EgressProxyPort, ProcSys: "/nonexistent/sbx-test",
		Iface: func(string) (string, error) { return "br-test", nil },
		Run:   func(context.Context, ...string) (string, error) { return "", errors.New("lock held") }}

	var warned []string

	installEgressBridgeGuard(g, "198.18.9.1", true, false, func(m string) { warned = append(warned, m) })

	if len(warned) != 1 || !strings.Contains(warned[0], "SBX-EG198-18-9-1") {
		t.Fatalf("warnings = %q, want one naming the chain", warned)
	}

	// The create goes on, so the warning says what that means and how a caller checks.
	for _, want := range []string{"stays open", "root `sbx serve`", "iptables -S SBX-EG198-18-9-1", "iptables -t mangle -S SBX-EG198-18-9-1"} {
		if !strings.Contains(warned[0], want) {
			t.Errorf("warning lacks %q: %s", want, warned[0])
		}
	}
}

// fc repeats the subnet size of provider.egressSubnetBits: the peers rule is the bridge's own /24.
func TestEgressBridgePeersMatchTheSubnetSbxCreates(t *testing.T) {
	for _, name := range []string{"a", "demo", "sandbox-42"} {
		subnet := egressSubnet(name, 0)

		peers := fc.EgressBridge{GW: egressBridgeGateway(subnet)}.Peers()
		if peers != subnet.String() {
			t.Fatalf("%s: peers %s, subnet %s", name, peers, subnet)
		}
	}
}
