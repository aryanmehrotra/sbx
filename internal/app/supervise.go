package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/aryanmehrotra/sbx/internal/cli"
	"github.com/aryanmehrotra/sbx/internal/osb"
	"github.com/aryanmehrotra/sbx/internal/osbclient"
	"github.com/aryanmehrotra/sbx/internal/supervise"
)

// runSupervise runs a spec's program in a sandbox from start to exit, for a service manager
// (a systemd unit, a cron line) to own. It exits with the program's own status.
func runSupervise(args []string) error {
	fs := newFlagSet("supervise")
	envFile := fs.String("env-file", "", "NAME=value lines holding the spec's secrets")
	stateFile := fs.String("state-file", "", "where the sandbox id is recorded, for --rm when the server is down")
	remove := fs.Bool("rm", false, "only delete the sandbox this spec left behind")
	flagURL := fs.String("url", "", "OpenSandbox server (default $SBX_OSB_URL, $OPEN_SANDBOX_DOMAIN, or "+defaultOSBURL+")")
	flagKey := fs.String("key", "", "API key (default $SBX_OSB_KEY, $OPEN_SANDBOX_API_KEY, or the local server's)")
	positional := parsePositional(fs, args)

	if len(positional) != 1 {
		return missing("supervise", "one spec file")
	}

	f, err := os.Open(positional[0])
	if err != nil {
		return err
	}

	spec, err := supervise.LoadSpec(f)

	_ = f.Close()

	if err != nil {
		return err
	}

	url, key := osbTarget(*flagURL, *flagKey, os.Getenv)
	key = withLocalKey(url, key, func() string {
		dir, err := osb.DefaultStateDir()
		if err != nil {
			return ""
		}

		return osb.ReadKey(dir)
	})

	client, err := osbclient.New(url, key, osbclient.WithUserAgent("sbx-supervise/"+version))
	if err != nil {
		return err
	}

	r := &supervise.Runner{
		Client: client, Host: supervise.OS{}, StateFile: *stateFile,
		Stdout: os.Stdout, Stderr: os.Stderr,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *remove {
		return r.Remove(ctx, spec.Name)
	}

	env, err := spec.ReadEnv(*envFile)
	if err != nil {
		return err
	}

	status, err := r.Run(ctx, spec, env)

	// Being told to stop is how a service manager ends this; the sandbox is already deleted.
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return &cli.ChildExit{Code: 143}
	}

	if status == supervise.TimedOut && err != nil {
		fmt.Fprintf(os.Stderr, "sbx: %v\n", err)

		return &cli.ChildExit{Code: status}
	}

	if err != nil {
		return err
	}

	if status != 0 {
		return &cli.ChildExit{Code: status}
	}

	return nil
}
