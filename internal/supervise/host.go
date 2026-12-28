package supervise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aryanmehrotra/sbx/internal/execdctl"
	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/osb"
	"github.com/aryanmehrotra/sbx/internal/provider"
)

// Host is the machine the sandbox runs on: docker and the firewall, which the API says nothing
// about and which decide whether the sandbox is what was asked for.
type Host interface {
	// Command returns a command's standard output.
	Command(ctx context.Context, name string, args ...string) (string, error)
	// Stream runs a command and copies its output as it arrives.
	Stream(ctx context.Context, out, errOut io.Writer, name string, args ...string) error
	// ReadFile reads a host file.
	ReadFile(path string) (string, error)
}

// OS is the real host.
type OS struct{}

// Command implements Host.
func (OS) Command(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)

	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}

		return "", fmt.Errorf("%s %s: %w", name, args[0], err)
	}

	return strings.TrimSpace(string(out)), nil
}

// Stream implements Host.
func (OS) Stream(ctx context.Context, out, errOut io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = out, errOut

	return cmd.Run()
}

// ReadFile implements Host.
func (OS) ReadFile(path string) (string, error) {
	b, err := os.ReadFile(filepath.Clean(path))

	return strings.TrimSpace(string(b)), err
}

// container is the sandbox's own container, not its egress helper.
func (r *Runner) container(ctx context.Context, id string) (string, error) {
	out, err := r.Host.Command(ctx, "docker", "ps", "-aq", "--no-trunc",
		"--filter", "label=sbx.sandbox="+id, "--filter", "label=sbx.service=sandbox")
	if err != nil {
		return "", err
	}

	ids := strings.Fields(out)
	if len(ids) != 1 {
		return "", fmt.Errorf("sandbox %s has %d containers on this docker, not 1 - is the API "+
			"serving another engine?", id, len(ids))
	}

	return ids[0], nil
}

// verifyRuntime refuses a container on a weaker runtime than the spec asked for.
func (r *Runner) verifyRuntime(ctx context.Context, ctr, tier string) error {
	if tier == "container" {
		return nil
	}

	want := map[string]string{"gvisor": "runsc"}[tier]
	if want == "" {
		return fmt.Errorf("isolation %q cannot be verified here; only gvisor or container", tier)
	}

	got, err := r.Host.Command(ctx, "docker", "inspect", "-f", "{{.HostConfig.Runtime}}", ctr)
	if err != nil {
		return err
	}

	if got != want {
		return fmt.Errorf("the sandbox is on runtime %q, not %q", got, want)
	}

	return nil
}

// verifyHeld refuses a container whose program is already running: a daemon too old to know
// sbx.hold starts it at once. The image must not declare the variable itself, or its own
// environment would answer for the daemon.
func (r *Runner) verifyHeld(ctx context.Context, ctr string) error {
	image, err := r.Host.Command(ctx, "docker", "inspect", "-f", "{{.Image}}", ctr)
	if err != nil {
		return err
	}

	declared, err := r.Host.Command(ctx, "docker", "image", "inspect", "-f", "{{json .Config.Env}}", image)
	if err != nil {
		return err
	}

	if strings.Contains(declared, `"`+execdctl.EnvHold+"=") {
		return fmt.Errorf("the image sets %s, which is sbx's own", execdctl.EnvHold)
	}

	out, err := r.Host.Command(ctx, "docker", "inspect", "-f", "{{json .Config.Env}}", ctr)
	if err != nil {
		return err
	}

	var env []string
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		return fmt.Errorf("docker did not describe the sandbox: %w", err)
	}

	if !slices.Contains(env, execdctl.EnvHold+"="+execdctl.HoldSignal) {
		return errors.New("the sandbox is not held: the sbx daemon is older than this command")
	}

	return nil
}

// verifyGuard checks that the host's own addresses are closed to the sandbox. sbx installs that
// guard and only warns when it cannot, so a caller running untrusted code has to look. It is
// installed on the daemon's next discovery pass, hence the retries.
func (r *Runner) verifyGuard(ctx context.Context, ctr, id string) error {
	var why error

	for i := 0; ; i++ {
		if why = r.guardOnce(ctx, ctr, id); why == nil {
			return nil
		}

		if i >= r.guardTries() {
			return fmt.Errorf("the host is not guarded from this sandbox: %w", why)
		}

		if err := pause(ctx, r.tick()); err != nil {
			return err
		}
	}
}

func (r *Runner) guardOnce(ctx context.Context, ctr, id string) error {
	network := "sbx-noegress-" + id

	out, err := r.Host.Command(ctx, "docker", "network", "inspect", network, "-f",
		"{{(index .IPAM.Config 0).Gateway}}|{{.EnableIPv6}}|{{with index .Options \"com.docker.network.bridge.name\"}}{{.}}{{end}}|{{.Id}}")
	if err != nil {
		return err
	}

	f := strings.Split(out, "|")
	if len(f) != 4 || net.ParseIP(f[0]).To4() == nil {
		return fmt.Errorf("network %s has no IPv4 gateway", network)
	}

	gw, v6, bridge := f[0], f[1], f[2]
	if v6 != "false" {
		return fmt.Errorf("network %s has IPv6 %q, which the guard does not cover", network, v6)
	}

	if bridge == "" {
		if len(f[3]) < 12 {
			return fmt.Errorf("network %s reports no bridge", network)
		}

		bridge = "br-" + f[3][:12]
	}

	out, err = r.Host.Command(ctx, "docker", "inspect", "-f", `{{json .Config.Labels}}`, ctr)
	if err != nil {
		return err
	}

	var labels map[string]string
	if err := json.Unmarshal([]byte(out), &labels); err != nil {
		return fmt.Errorf("docker did not describe the sandbox: %w", err)
	}

	// A filter this host's daemon runs has one port open on the gateway; anything else, none.
	door := labels["sbx.egress.gateway"] != "" && labels["sbx.egress.stat"] == ""

	guarded := r.Guarded
	if guarded == nil {
		guarded = func(ctx context.Context, b fc.EgressBridge) (bool, error) {
			return fc.NewGuard(provider.EgressProxyPort).Whole(ctx, b)
		}
	}

	whole, err := guarded(ctx, fc.EgressBridge{Iface: bridge, GW: gw, NoDoor: !door})
	if err != nil {
		return err
	}

	if !whole {
		return fmt.Errorf("the guard rules of %s are not all in place, in order", bridge)
	}

	return nil
}

// imageCommand is the argv docker would run for the image, pulling it first if it is not here.
func (r *Runner) imageCommand(ctx context.Context, image string, args []string) ([]string, error) {
	const format = "{{json .Config.Entrypoint}}|||{{json .Config.Cmd}}"

	out, err := r.Host.Command(ctx, "docker", "image", "inspect", "-f", format, image)
	if err != nil {
		if _, perr := r.Host.Command(ctx, "docker", "pull", "-q", image); perr != nil {
			return nil, perr
		}

		if out, err = r.Host.Command(ctx, "docker", "image", "inspect", "-f", format, image); err != nil {
			return nil, err
		}
	}

	ep, cmd, ok := strings.Cut(out, "|||")
	if !ok {
		return nil, fmt.Errorf("docker did not describe %s", image)
	}

	var entry, command []string

	if err := errors.Join(json.Unmarshal([]byte(ep), &entry), json.Unmarshal([]byte(cmd), &command)); err != nil {
		return nil, fmt.Errorf("reading the command of %s: %w", image, err)
	}

	if len(args) > 0 {
		command = args
	}

	argv := append(entry, command...)
	if len(argv) == 0 {
		return nil, fmt.Errorf("image %s has no command: set create.entrypoint", image)
	}

	return argv, nil
}

// exitCode waits for the container to end.
func (r *Runner) exitCode(ctx context.Context, ctr string) (int, error) {
	out, err := r.Host.Command(ctx, "docker", "wait", ctr)
	if err != nil {
		return 0, err
	}

	return strconv.Atoi(out)
}

// verifyAgent checks Docker itself before handing over a vault or releasing PID 1.
// An older server can accept an extension without applying it.
func (r *Runner) verifyAgent(ctx context.Context, ctr string, limits map[string]string) error {
	var c struct {
		Privileged     *bool
		ReadonlyRootfs bool
		PidsLimit      int64
		NanoCpus       int64
		Memory         int64
		SecurityOpt    []string
		Tmpfs          map[string]string
	}

	out, err := r.Host.Command(ctx, "docker", "inspect", "-f", "{{json .HostConfig}}", ctr)
	if err != nil || json.Unmarshal([]byte(out), &c) != nil {
		return errors.New("cannot verify agent-v1 in docker inspect")
	}

	nnp := slices.Contains(c.SecurityOpt, "no-new-privileges") ||
		slices.Contains(c.SecurityOpt, "no-new-privileges=true")
	if !nnp || c.Privileged == nil || *c.Privileged || !c.ReadonlyRootfs ||
		c.PidsLimit <= 0 || c.PidsLimit > 256 || c.Tmpfs["/tmp"] != provider.AgentScratch ||
		!osb.MatchesResourceLimits(limits, c.NanoCpus, c.Memory) {
		return errors.New("docker did not apply the agent-v1 controls or requested resource limits")
	}

	return nil
}
