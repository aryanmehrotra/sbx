package supervise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aryanmehrotra/sbx/internal/execdctl"
	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/osbclient"
)

const (
	metadataKey = "supervise-name"

	// TimedOut is the status of a run ended by its own time limit, as `timeout` reports it.
	TimedOut = 124
)

// trustVault makes the vault's CA trusted by the tools that read a bundle from the environment.
// The image's own roots are kept, so hosts with no credential still verify.
const trustVault = `if [ -n "${SBX_CREDENTIAL_VAULT_CA:-}" ]; then
  b=/tmp/.sbx-ca.pem
  : > "$b"
  for f in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
    if [ -r "$f" ]; then cat "$f" >> "$b"; break; fi
  done
  cat "$SBX_CREDENTIAL_VAULT_CA" >> "$b" || exit 70
  export SSL_CERT_FILE="$b" CURL_CA_BUNDLE="$b" REQUESTS_CA_BUNDLE="$b" GIT_SSL_CAINFO="$b"
fi
`

// Runner supervises one spec.
type Runner struct {
	Client *osbclient.Client
	Host   Host

	// StateFile records the sandbox id, so it can be removed when the API is not answering.
	StateFile string

	Stdout, Stderr io.Writer

	// Tick is the interval between looks at the sandbox; zero is 2s.
	Tick time.Duration
	// GuardTries bounds the wait for the host guard; zero is 30.
	GuardTries int
	// Guarded reports whether the host's firewall rules for a bridge are all in place; nil is
	// sbx's own check, on this machine's iptables.
	Guarded func(context.Context, fc.EgressBridge) (bool, error)
}

func (r *Runner) tick() time.Duration {
	if r.Tick > 0 {
		return r.Tick
	}

	return 2 * time.Second
}

func (r *Runner) guardTries() int {
	if r.GuardTries > 0 {
		return r.GuardTries
	}

	return 30
}

// Run creates the sandbox, waits for the program to end and deletes the sandbox. It returns the
// program's status. An error means the run could not be carried out or was lost.
func (r *Runner) Run(ctx context.Context, spec Spec, env map[string]string) (status int, err error) {
	profile, err := spec.hardening()
	if err != nil {
		return 0, err
	}

	if profile != "" {
		spec.Create.Extensions = maps.Clone(spec.Create.Extensions)
		spec.Create.Extensions["sbx.hardening"] = profile
	}

	if err := r.Remove(ctx, spec.Name); err != nil {
		return 0, fmt.Errorf("removing what an earlier run left: %w", err)
	}

	if spec.TimeoutSeconds > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, time.Duration(spec.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	req, err := r.createRequest(ctx, spec, env)
	if err != nil {
		return 0, err
	}

	// Deferred before the create, which can fail after the server has made the sandbox. It has
	// its own context: a cancelled run is exactly when the sandbox, and the vault in it, must
	// still be removed.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()

		if derr := r.Remove(cleanup, spec.Name); derr != nil {
			err = errors.Join(err, fmt.Errorf("a sandbox named %s may still be there: %w", spec.Name, derr))
		}
	}()

	created, err := r.Client.CreateSandbox(ctx, req)
	if err != nil {
		return 0, fmt.Errorf("creating the sandbox: %w", redact(err, env))
	}

	if r.StateFile != "" {
		if err := os.WriteFile(r.StateFile, []byte(created.ID+"\n"), 0o600); err != nil {
			return 0, err
		}
	}

	status, err = r.supervise(ctx, spec, env, created.ID)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return TimedOut, fmt.Errorf("the run passed its limit of %ds", spec.TimeoutSeconds)
	}

	return status, err
}

func (r *Runner) createRequest(ctx context.Context, spec Spec, env map[string]string) (osbclient.CreateRequest, error) {
	req := spec.Create
	argv := req.Entrypoint

	if len(argv) == 0 {
		var err error
		if argv, err = r.imageCommand(ctx, req.Image.URI, spec.Args); err != nil {
			return req, err
		}
	}

	req.Entrypoint = argv
	if spec.Vault != nil {
		req.Entrypoint = append([]string{"/bin/sh", "-c", trustVault + `exec "$@"`, "sh"}, argv...)
	}

	// The program is started by release, after the sandbox has been checked. sbx's own PID 1
	// holds it, so nothing from the image runs before then.
	req.Extensions = maps.Clone(req.Extensions)
	req.Extensions["sbx.hold"] = execdctl.HoldSignal

	req.Env = maps.Clone(req.Env)
	if req.Env == nil {
		req.Env = map[string]string{}
	}

	for _, n := range spec.SecretEnv {
		req.Env[n] = env[n]
	}

	req.Metadata = maps.Clone(req.Metadata)
	if req.Metadata == nil {
		req.Metadata = map[string]string{}
	}

	req.Metadata[metadataKey] = spec.Name

	// A backstop for a supervisor that dies and is not restarted: the server deletes the sandbox.
	if req.Timeout == nil && spec.TimeoutSeconds > 0 {
		limit := spec.TimeoutSeconds + 120
		req.Timeout = &limit
	}

	return req, nil
}

func (r *Runner) supervise(ctx context.Context, spec Spec, env map[string]string, id string) (int, error) {
	if err := r.waitRunning(ctx, id); err != nil {
		if ctx.Err() == nil {
			err = redact(err, env) // the status message is the runtime's words
		}

		return 0, err
	}

	ctr, err := r.container(ctx, id)
	if err != nil {
		return 0, err
	}

	if err := r.verifyRuntime(ctx, ctr, spec.Create.Extensions["sbx.isolation"]); err != nil {
		return 0, err
	}

	if spec.Create.Extensions["sbx.hardening"] != "" {
		if err := r.verifyAgent(ctx, ctr, spec.Create.ResourceLimits); err != nil {
			return 0, err
		}
	}

	if err := r.verifyHeld(ctx, ctr); err != nil {
		return 0, err
	}

	if err := r.verifyGuard(ctx, ctr, id); err != nil {
		return 0, err
	}

	if spec.Vault != nil {
		if err := r.Client.CreateCredentialVault(ctx, id, vaultBody(spec.Vault, env)); err != nil {
			return 0, fmt.Errorf("loading the credential vault: %w", redact(err, env))
		}
	}

	if _, err := r.Host.Command(ctx, "docker", "kill", "-s", "USR2", ctr); err != nil {
		return 0, fmt.Errorf("starting the program: %w", err)
	}

	// The service manager's caller reads this line: every check has passed and the program runs.
	fmt.Fprintf(r.Stderr, "sbx: %s is running\n", spec.Name)

	runCtx, stop := context.WithCancel(ctx)
	defer stop()

	logged := make(chan struct{})

	go func() {
		defer close(logged)

		// Best effort: the status comes from docker wait, not from here.
		_ = r.Host.Stream(runCtx, r.Stdout, r.Stderr, "docker", "logs", "-f", ctr)
	}()

	type result struct {
		code int
		err  error
	}

	done := make(chan result, 1)

	go func() {
		code, err := r.exitCode(runCtx, ctr)
		done <- result{code, err}
	}()

	// The vault lives in the daemon's memory. After a daemon restart the program's requests
	// leave without credentials and nothing else says so, so the run is ended and begun again.
	misses, unguarded := 0, 0

	for {
		select {
		case res := <-done:
			select {
			case <-logged:
			case <-time.After(r.tick()):
			}

			return res.code, res.err
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(r.tick()):
		}

		// A firewall reload takes the rules with it. A container that has ended has no bridge to
		// guard, so one miss is not enough.
		if err := r.guardOnce(runCtx, ctr, id); err != nil {
			if unguarded++; unguarded >= 2 {
				// Removed here and not only through the API, which may be the thing that is down.
				if _, rmErr := r.Host.Command(context.WithoutCancel(ctx), "docker", "rm", "-f", ctr); rmErr != nil {
					err = errors.Join(err, rmErr)
				}

				return 0, fmt.Errorf("the host is no longer guarded from this sandbox: %w", err)
			}
		} else {
			unguarded = 0
		}

		if spec.Vault == nil {
			continue
		}

		if err := r.Client.CheckCredentialVault(ctx, id); err != nil {
			if misses++; misses >= 2 {
				return 0, fmt.Errorf("the credential vault is gone, so the program can no longer "+
					"authenticate: %w", err)
			}

			continue
		}

		misses = 0
	}
}

func vaultBody(v *Vault, env map[string]string) map[string]any {
	creds := make([]map[string]any, 0, len(v.Credentials))
	for _, c := range v.Credentials {
		creds = append(creds, map[string]any{
			"name":   c.Name,
			"source": map[string]any{"type": "inline", "value": env[c.FromEnv]},
		})
	}

	return map[string]any{"credentials": creds, "bindings": v.Bindings}
}

func (r *Runner) waitRunning(ctx context.Context, id string) error {
	for {
		got, err := r.Client.GetSandbox(ctx, id)
		if err != nil {
			return err
		}

		switch got.Status.State {
		case osbclient.StateRunning:
			return nil
		case osbclient.StatePending:
		default:
			return fmt.Errorf("the sandbox is %s: %s", got.Status.State, got.Status.Message)
		}

		if err := pause(ctx, r.tick()/4); err != nil {
			return err
		}
	}
}

// Remove deletes every sandbox of this name. With the API not answering it removes the last
// recorded container directly and still reports the failure.
func (r *Runner) Remove(ctx context.Context, name string) error {
	list, err := r.Client.ListSandboxes(ctx, osbclient.ListOptions{
		Metadata: map[string]string{metadataKey: name}, PageSize: 100,
	})
	if err != nil {
		return errors.Join(err, r.removeRecorded(ctx))
	}

	for _, sb := range list.Items {
		err := r.Client.DeleteSandbox(ctx, sb.ID)
		if err != nil && osbclient.StatusOf(err) != http.StatusNotFound {
			return errors.Join(err, r.removeRecorded(ctx))
		}
	}

	return nil
}

func (r *Runner) removeRecorded(ctx context.Context) error {
	if r.StateFile == "" {
		return nil
	}

	id, err := r.Host.ReadFile(r.StateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil || !nameRe.MatchString(id) {
		return fmt.Errorf("cannot read the sandbox id in %s", r.StateFile)
	}

	out, err := r.Host.Command(ctx, "docker", "ps", "-aq", "--filter", "label=sbx.sandbox="+id)
	if err != nil {
		return err
	}

	if ids := strings.Fields(out); len(ids) > 0 {
		if _, err := r.Host.Command(ctx, "docker", append([]string{"rm", "-f"}, ids...)...); err != nil {
			return err
		}
	}

	return nil
}

// redact removes secret values from an error, in case a server echoes what it was sent.
func redact(err error, secrets map[string]string) error {
	msg := err.Error()

	for _, v := range secrets {
		if v == "" {
			continue
		}

		msg = strings.ReplaceAll(msg, v, "[secret]")

		// As a server that echoes its input in JSON would write it.
		if b, err := json.Marshal(v); err == nil {
			msg = strings.ReplaceAll(msg, strings.Trim(string(b), `"`), "[secret]")
		}
	}

	return errors.New(msg)
}
