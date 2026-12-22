package provider

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aryanmehrotra/sbx/internal/fc"
)

// A container that is started again - after a reboot, or a wake with no daemon - has its bridge's
// guard checked before docker starts it.
func TestStartChecksTheBridgeGuardFirst(t *testing.T) {
	type call struct {
		gw           string
		door         bool
		startsBefore int
	}

	old := ensureStartGuard
	t.Cleanup(func() { ensureStartGuard = old })

	for name, c := range map[string]struct {
		labels map[string]string
		want   []call
	}{
		"filtered":             {map[string]string{labelEgressGateway: "198.18.4.1"}, []call{{gw: "198.18.4.1", door: true}}},
		"deny":                 {map[string]string{labelEgressDenyGateway: "198.18.4.1"}, []call{{gw: "198.18.4.1"}}},
		"a container's filter": {map[string]string{labelEgressGateway: "198.18.4.1", labelEgressStat: "127.0.0.1:1"}, nil},
		"no egress rules":      {map[string]string{labelSandbox: "x"}, nil},
	} {
		f := &fakeEngine{labels: c.labels}
		d := dockerAgainst(t, f)

		var got []call

		ensureStartGuard = func(gw string, door bool) { got = append(got, call{gw, door, f.starts}) }

		if err := d.Start(context.Background(), "sbx-x-db"); err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(got, c.want) || f.starts != 1 {
			t.Errorf("%s: guard calls %+v, starts %d; want %+v and 1", name, got, f.starts, c.want)
		}
	}
}

func TestADenyServiceIsFoundByLabelOrByItsNetwork(t *testing.T) {
	ports := pairLabel([]string{"20000"}, []string{"40000"})

	var legacy container

	legacy.Labels = map[string]string{labelSandbox: "s", labelPorts: ports}
	legacy.NetworkSettings.Networks = map[string]struct {
		Gateway string `json:"Gateway"`
	}{egressNetwork("s"): {Gateway: "198.18.4.1"}}

	labelled := container{Labels: map[string]string{labelSandbox: "s", labelPorts: ports, labelEgressDenyGateway: "198.18.4.1"}}

	for name, c := range map[string]container{"network": legacy, "label": labelled} {
		if u, ok := unitOf(c); !ok || u.EgressDenyGateway != "198.18.4.1" || u.EgressGateway != "" {
			t.Errorf("%s: %+v, %v", name, u, ok)
		}
	}

	legacy.Labels[labelEgressGateway] = "198.18.4.1"

	if u, _ := unitOf(legacy); u.EgressDenyGateway != "" {
		t.Errorf("a filtered service was taken for a deny one: %+v", u)
	}
}

func TestInstallEgressBridgeGuardOpensNoPortForADenyBridge(t *testing.T) {
	var cmds []string

	g := &fc.Guard{Port: EgressProxyPort, ProcSys: "/nonexistent/sbx-test",
		Iface: func(string) (string, error) { return "br-test", nil },
		Run: func(_ context.Context, args ...string) (string, error) {
			cmds = append(cmds, strings.Join(args, " "))
			if slices.Contains(args, "-C") {
				return "", context.Canceled // missing
			}

			return "", nil
		}}

	installEgressBridgeGuard(g, "198.18.9.1", false, func(m string) { t.Error(m) })

	all := strings.Join(cmds, "\n")
	if !strings.Contains(all, "-I INPUT 1 -i br-test") || strings.Contains(all, "-A SBX-EG198-18-9-1 -p tcp") || strings.Contains(all, "-t mangle -A SBX-EG198-18-9-1 -p tcp") {
		t.Fatalf("commands:\n%s", all)
	}
}
