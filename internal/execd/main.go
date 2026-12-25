//go:build unix

package execd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/aryanmehrotra/sbx/internal/execdctl"
)

// defaultGrace is upstream's EXECD_API_GRACE_SHUTDOWN default.
const defaultGrace = 200 * time.Millisecond

// forwarded are the signals passed on to the child, the set upstream forwards. SIGCHLD is the
// reaper's and SIGKILL/SIGSTOP cannot be caught.
var forwarded = []os.Signal{
	syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT,
	syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGWINCH,
}

// Main is `sbx execd`. It returns the process exit status: the child's when there is one.
func Main(args []string) int {
	return run(args, os.Stderr)
}

// beforeServe runs just before execd starts answering requests. It does nothing in production;
// a test sets it to signal execd at that exact moment, which a timing-based test would only
// hit by luck.
var beforeServe = func() {}

func run(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("execd", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: sbx execd [--addr %s] [--vsock-port N] [-- command args...]\n\n"+
			"The OpenSandbox execd API, for inside a sandbox. Environment:\n"+
			"  %s  token clients must send in %s (unset: no auth)\n"+
			"  %s  how long to keep serving after the command exits (default %s)\n"+
			"  %s  file of KEY=VALUE lines added to every command's environment\n"+
			"  %s  secret a Firecracker host presents to seal and re-key this execd (unset: refused)\n",
			DefaultAddr, EnvAccessToken, AccessTokenHeader, EnvGraceShutdown, defaultGrace, EnvExtraEnvs, execdctl.EnvControlSecret)
	}

	addr := fs.String("addr", DefaultAddr, "TCP address to serve the execd API on (empty: no TCP listener)")
	vsockPort := fs.Uint("vsock-port", 0,
		"also serve the API on this AF_VSOCK port, as a Firecracker guest agent (linux/amd64, linux/arm64; 0: off)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return 2
	}

	logger := log.New(stderr, "sbx execd: ", log.LstdFlags)

	grace := defaultGrace

	if v := os.Getenv(EnvGraceShutdown); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			logger.Printf("%s=%q is not a duration; use a Go duration such as 200ms or 2s", EnvGraceShutdown, v)
			return 2
		}

		grace = d
	}

	shutdownGrace.Store(int64(grace))

	// Read, then removed from our own environment, so no child - the entrypoint included -
	// inherits the token.
	token := os.Getenv(EnvAccessToken)
	_ = os.Unsetenv(EnvAccessToken)

	// The same for the control secret, which is the host's alone.
	secret := os.Getenv(execdctl.EnvControlSecret)
	_ = os.Unsetenv(execdctl.EnvControlSecret)

	hold := os.Getenv(execdctl.EnvHold) == execdctl.HoldSignal
	_ = os.Unsetenv(execdctl.EnvHold)

	child := fs.Args()

	// Reap when orphans will come to us: as PID 1 always, and on Linux whenever there is an
	// entrypoint, by asking to be its subreaper.
	reap := os.Getpid() == 1
	if !reap && len(child) > 0 && becomeSubreaper() == nil {
		reap = true
	}

	srv, err := New(Options{
		AccessToken: token, Reap: reap, Logger: logger,
		ControlSecret: secret,
		// Serving vsock means a Firecracker host is on the other end of it, and the control calls
		// belong there only.
		ControlOverVsockOnly: *vsockPort != 0,
	})
	if err != nil {
		logger.Print(err)
		return 1
	}
	defer srv.Close()

	lns, code := listeners(*addr, *vsockPort, logger)
	if lns == nil {
		return code
	}

	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 30 * time.Second, ErrorLog: logger, ConnContext: connContext}

	// The handlers go in before the first request can be answered. Registered after, a SIGTERM
	// sent as soon as execd answered - a stop right after a start - landed in the gap and took
	// Go's default action: the process died with no graceful shutdown and exit -1.
	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, forwarded...)
	defer signal.Stop(sigs)

	// One slot per listener, so a listener that stops never blocks on a send nobody reads.
	served := make(chan error, len(lns))

	beforeServe()

	for _, ln := range lns {
		go func() { served <- hs.Serve(ln) }()
	}

	if len(child) == 0 {
		return serveOnly(hs, served, sigs, logger)
	}

	if hold {
		if code, released := awaitRelease(hs, served, sigs, logger); !released {
			return code
		}
	}

	cmd := exec.Command(child[0], child[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	p, err := srv.procs.start(cmd)
	if err != nil {
		logger.Printf("start %q: %v", child[0], err)
		shutdown(hs, 0)

		// 127 and 126 are what a shell would have exited with, so an orchestrator that reads
		// the container's exit code sees the usual meaning.
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return 127
		}

		return 126
	}

	for {
		select {
		case sig := <-sigs:
			// By pid, not through os.Process: finish() releases that handle concurrently.
			if s, ok := sig.(syscall.Signal); ok {
				_ = syscall.Kill(p.pid, s)
			}
		case err := <-served:
			// The API died under a running entrypoint. Keep the entrypoint's lifecycle - the
			// sandbox's workload matters more than its control plane - but say so.
			logger.Printf("execd API stopped: %v; the command keeps running without it", err)

			served = nil
		case <-p.done:
			code := p.exitCode()

			// The grace keeps the API up for a moment, so a client that ran the command
			// that ended the entrypoint can still read how it ended.
			// Read now, not at startup: a warm-pool claim can set it after execd started.
			g := time.Duration(shutdownGrace.Load())

			time.Sleep(g)
			shutdown(hs, g)

			return code
		}
	}
}

func serveOnly(hs *http.Server, served chan error, sigs chan os.Signal, logger *log.Logger) int {
	for {
		select {
		case err := <-served:
			logger.Printf("serve: %v", err)
			return 1
		case sig := <-sigs:
			if sig == syscall.SIGTERM || sig == syscall.SIGINT || sig == syscall.SIGQUIT {
				shutdown(hs, 5*time.Second)
				return 0
			}
		}
	}
}

// awaitRelease blocks until the host sends SIGUSR2. A stop ends execd with the status a shell
// reports for that signal, the entrypoint never started.
func awaitRelease(hs *http.Server, served chan error, sigs chan os.Signal, logger *log.Logger) (int, bool) {
	for {
		select {
		case err := <-served:
			logger.Printf("serve: %v", err)
			return 1, false
		case sig := <-sigs:
			switch sig {
			case syscall.SIGUSR2:
				return 0, true
			case syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT:
				shutdown(hs, 0)
				s, _ := sig.(syscall.Signal)
				return 128 + int(s), false
			}
		}
	}
}

// shutdown stops accepting and gives in-flight requests up to wait before cutting them.
// Streams never finish on their own, so the cut is expected, not an error.
func shutdown(hs *http.Server, wait time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()

	if err := hs.Shutdown(ctx); err != nil {
		_ = hs.Close()
	}
}

// listeners opens what execd serves on: TCP at addr unless it is empty, and AF_VSOCK at
// vsockPort unless it is 0. Both may run - the TCP one is what the docker and kubernetes
// providers reach, the vsock one is how a Firecracker host does. On failure it returns nil and
// the exit status: 2 for a flag this platform cannot honour, 1 for a listener that would not open.
func listeners(addr string, vsockPort uint, logger *log.Logger) ([]net.Listener, int) {
	if addr == "" && vsockPort == 0 {
		logger.Print("nothing to serve on: --addr is empty and --vsock-port is 0; set one of them")
		return nil, 2
	}

	// 0xFFFFFFFF is VMADDR_PORT_ANY, which asks the kernel to pick - and a host has to know the
	// port to CONNECT to it.
	if vsockPort >= 0xFFFFFFFF {
		logger.Printf("--vsock-port %d is out of range; use a port from 1 to 4294967294", vsockPort)
		return nil, 2
	}

	var lns []net.Listener

	closeAll := func() {
		for _, l := range lns {
			_ = l.Close()
		}
	}

	if vsockPort != 0 {
		ln, err := listenVsock(uint32(vsockPort))
		if err != nil {
			logger.Print(err)

			if errors.Is(err, errVsockUnsupported) {
				return nil, 2
			}

			return nil, 1
		}

		lns = append(lns, ln)
	}

	if addr != "" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			closeAll()
			logger.Printf("listen on %s: %v; pass a free address with --addr", addr, err)

			return nil, 1
		}

		lns = append(lns, ln)
	}

	return lns, 0
}
