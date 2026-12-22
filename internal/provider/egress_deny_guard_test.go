package provider

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/spec"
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

		ensureStartGuard = func(_ context.Context, gw string, door bool) { got = append(got, call{gw, door, f.starts}) }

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

	installEgressBridgeGuard(g, "198.18.9.1", false, false, func(m string) { t.Error(m) })

	all := strings.Join(cmds, "\n")
	if !strings.Contains(all, "-I INPUT 1 -i br-test") || strings.Contains(all, "-A SBX-EG198-18-9-1 -p tcp") || strings.Contains(all, "-t mangle -A SBX-EG198-18-9-1 -p tcp") {
		t.Fatalf("commands:\n%s", all)
	}
}

// Create guards the bridge before anything is on it, with a port only where a filter listens, and
// labels a deny service so the daemon can repair and release that guard.
func TestCreateGuardsTheBridgeBeforeTheContainerRuns(t *testing.T) {
	old := createGuard
	t.Cleanup(func() { createGuard = old })

	for name, c := range map[string]struct {
		svc  spec.Service
		door bool
	}{
		"deny":     {svc: spec.Service{Image: "redis:7-alpine", Ports: []int{6379}, Egress: spec.EgressDeny}},
		"filtered": {svc: spec.Service{Image: "redis:7-alpine", Ports: []int{6379}, EgressAllow: []string{"example.com"}}, door: true},
	} {
		_, record := fakeDocker(t, "127.0.0.1")

		var doors []bool

		createGuard = func(gw string, door, fresh bool) {
			if !fresh {
				t.Errorf("%s: this create made the network, so its bridge is fresh", name)
			}

			if _, err := os.Stat(record); err == nil {
				t.Errorf("%s: guarded after the container ran", name)
			}

			if gw != "127.0.0.1" {
				t.Errorf("%s: guarded %q", name, gw)
			}

			doors = append(doors, door)
		}

		d := newDocker(dockerEndpoint{Network: "unix", Address: "/nonexistent/docker.sock"})

		if err := d.Create(context.Background(), "guarded", 3, 0, "db", c.svc,
			[]Endpoint{{Host: "127.0.0.1", Port: 20061}}, t.TempDir(), IsolationContainer); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if !slices.Equal(doors, []bool{c.door}) {
			t.Errorf("%s: guard doors %v, want [%v]", name, doors, c.door)
		}

		got, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		labelled := hasPair(strings.Split(strings.TrimSpace(string(got)), "\n"), "--label", labelEgressDenyGateway+"=127.0.0.1")
		if labelled == c.door {
			t.Errorf("%s: deny label present=%v", name, labelled)
		}
	}
}

// A checkpoint resume is a start too.
func TestResumeChecksTheBridgeGuardFirst(t *testing.T) {
	old := ensureStartGuard
	oldOS := hostOS
	hostOS = "linux" // the guard call does not depend on where the test runs

	t.Cleanup(func() { ensureStartGuard, hostOS = old, oldOS })

	dir, _ := fakeDocker(t, "127.0.0.1")
	script := "#!/bin/sh\ncase \"$1\" in info) echo true ;; start) : > " + filepath.Join(dir, "started") + " ;; esac\n"

	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	podman := "#!/bin/sh\n: > " + filepath.Join(dir, "started") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(podman), 0o755); err != nil {
		t.Fatal(err)
	}

	calls := 0
	ensureStartGuard = func(context.Context, string, bool) {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			t.Error("guarded after the start")
		}

		calls++
	}

	for _, address := range []string{"/nonexistent/docker.sock", "/nonexistent/podman.sock"} {
		d := dockerAgainst(t, &fakeEngine{labels: map[string]string{labelEgressDenyGateway: "198.18.4.1"}})
		d.endpoint = dockerEndpoint{Network: "unix", Address: address}
		calls = 0
		_ = os.Remove(filepath.Join(dir, "started"))

		if err := d.Restore(context.Background(), "sbx-x-db", "cp"); err != nil {
			t.Fatalf("%s: %v", address, err)
		}

		if _, err := os.Stat(filepath.Join(dir, "started")); err != nil || calls != 1 {
			t.Fatalf("%s: guard calls %d, started: %v", address, calls, err)
		}
	}
}
