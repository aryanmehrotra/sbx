//go:build gvisor

package provider

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aryanmehrotra/sbx/internal/spec"
)

// Run in the isolation job. A missing runtime there must fail the test.
func TestConcurrentAgentContainers(t *testing.T) {
	ep, err := resolveDockerHost("")
	if err != nil {
		t.Fatal(err)
	}
	d := newDocker(ep)
	if err := d.ProvidesIsolation(IsolationGVisor); err != nil {
		t.Fatal(err)
	}

	docker := func(args ...string) string {
		t.Helper()
		out, err := d.dockerWithin(t.Context(), args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	var names []string
	for i := range 2 {
		id := fmt.Sprintf("agenttest-%d-%d", time.Now().UnixNano(), i)
		svc := spec.Service{Image: "alpine:3", CPU: "1", Memory: "536870912", AgentHardening: true, Args: []string{"sleep", "120"}}
		slot, err := d.AllocSlot(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Create(t.Context(), id, slot, 0, "app", svc, nil, t.TempDir(), IsolationGVisor); err != nil {
			t.Fatal(err)
		}
		name := containerName(id, "app")
		t.Cleanup(func() {
			if _, err := d.docker("rm", "-fv", name); err != nil {
				t.Error(err)
			}
		})
		names = append(names, name)
	}

	for _, name := range names {
		const format = `{{index .HostConfig.Tmpfs "/tmp"}} {{.HostConfig.Runtime}} {{.HostConfig.Privileged}} ` +
			`{{.HostConfig.ReadonlyRootfs}} {{.HostConfig.PidsLimit}} {{.HostConfig.NanoCpus}} ` +
			`{{.HostConfig.Memory}} {{join .HostConfig.SecurityOpt ","}}`
		got := docker("inspect", "-f", format, name)
		const want = "rw,exec,nosuid,nodev,mode=1777,size=1g runsc false true 256 1000000000 536870912 no-new-privileges"
		if strings.TrimSuffix(got, "=true") != want {
			t.Fatalf("unexpected docker controls: %s", got)
		}

		// Both sandboxes stay up while a non-root user writes the same path.
		docker("exec", "-u", "65534:65534", name, "sh", "-ec", `test ! -e /tmp/marker; echo "$1" > /tmp/marker`, "sh", name)
		docker("exec", name, "sh", "-ec", `if touch /root/check 2>/dev/null; then exit 1; fi`)
	}
	for _, name := range names {
		if got := docker("exec", name, "cat", "/tmp/marker"); got != name {
			t.Fatalf("%s read %q from its private scratch", name, got)
		}
	}
}
