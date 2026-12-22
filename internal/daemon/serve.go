package daemon

// The daemon. It owns the ports in front of every sandbox so that nothing else has to own
// their lifecycle: a connection wakes what is behind a port, silence puts it back.
//
// The same binary is the local proxy and the in-cluster activator. Only the Provider and
// the addresses differ, because the policy - connect means wake, quiet means sleep - was
// never about containers.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/aryanmehrotra/sbx/internal/credvault"
	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/fc/hostcap"
	"github.com/aryanmehrotra/sbx/internal/logs"
	"github.com/aryanmehrotra/sbx/internal/provider"
	"github.com/aryanmehrotra/sbx/internal/snapshotpause"
	"github.com/aryanmehrotra/sbx/internal/spec"
	"strings"
)

// envOr is here rather than in main because the daemon is the only thing that reads
// configuration from the environment, and a flag default is the wrong place to discover
// that a variable existed.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return fallback
}

type errNotReady struct {
	name    string
	timeout time.Duration
}

func (e errNotReady) Error() string {
	return fmt.Sprintf("%s did not answer within %s", e.name, e.timeout)
}

func itoa(i int) string { return strconv.Itoa(i) }

// inCluster reports whether this process is a pod. Kubernetes always sets this.
func InCluster() bool { return os.Getenv("KUBERNETES_SERVICE_HOST") != "" }

// knock opens and immediately closes a connection, purely to ask for a wake.
func Knock(port int) {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+itoa(port), 2*time.Second)
	if err == nil {
		_ = c.Close()
	}
}

// Reachable reports whether anything accepts on a port.
//
// Knock deliberately discards its error - it is a wake signal, and a sandbox that is asleep
// with no daemon in front is not an error condition to knock on. This is the other question:
// can the address a caller was handed actually be connected to.
func Reachable(port int) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+itoa(port), 2*time.Second)
	if err != nil {
		return false
	}

	_ = c.Close()

	return true
}

// New builds a daemon that can be run in-process. Selftest uses it: the honest way to test
// the wake path is to run the real one, not a copy of its logic.
func New(p provider.Provider, idle, ready, refresh time.Duration) *daemon {
	return &daemon{
		provider:   p,
		idle:       idle,
		ready:      ready,
		refresh:    refresh,
		units:      map[string]*unit{},
		stop:       map[string]context.CancelFunc{},
		egress:     map[string]*egressProxy{},
		egressSeen: map[string]int64{},
	}
}

// Run drives discovery and reaping until ctx is done.
func (d *daemon) Run(ctx context.Context) { d.run(ctx) }

type daemon struct {
	provider provider.Provider

	// startupErr is why there is no provider, when there is none. Set only where the connect
	// endpoint was asked for, because that is the only case where staying up beats exiting.
	startupErr error

	// fronted are ports this process carries without discovering them - see --front.
	fronted map[int]fronted
	idle    time.Duration
	ready   time.Duration
	refresh time.Duration

	mu     sync.Mutex
	units  map[string]*unit              // ref -> unit
	stop   map[string]context.CancelFunc // ref -> listener cancel
	egress map[string]*egressProxy       // bridge gateway -> running egress filter

	// egressSeen is the last activity timestamp read from each container filter, so a reading
	// that has not moved does not stamp the sandbox awake. Without it every tick would look
	// like traffic and nothing with a filter would ever sleep - the same bug this feature
	// exists to fix, running the other way.
	egressSeen map[string]int64

	// endpoints caches where each container filter answers and its token - see egressdoors.go.
	endpoints filterEndpoints

	// egressCtl is the policy API, built on first use so a daemon constructed as a literal
	// (tests, selftest) gets one too. egressDir overrides where live policies are kept.
	egressOnce sync.Once
	egressCtl  *EgressControl
	egressDir  string

	// credvaults are the credential vaults of the filters this daemon hosts itself, built on
	// first use like egressCtl. A vault exists only beside a hosted filter, which is what keeps
	// a certificate authority's private key out of a container on a sandbox's own bridge
	// (internal/credvault).
	credvaultOnce sync.Once
	credvaults    *credvault.Registry

	// egressPort is where hosted filters listen; 0 is provider.EgressProxyPort. A field so a
	// test can host one without contending for the real port.
	egressPort int

	// egressGuard closes the host to the guests of the docker bridges whose filters this daemon
	// hosts (guardForEgress); built once, nil when the operator manages the firewall.
	egressGuardOnce sync.Once
	egressGuard     *fc.Guard

	// guards is the docker bridges' host guards by gateway, and egressSwept when orphan chains were
	// last looked for (planEgressGuards). Both under mu.
	guards      map[string]*egressGuard
	egressSwept time.Time

	// guardWarned is the last install failure logged per gateway (guardWarnChanged).
	guardWarnMu sync.Mutex
	guardWarned map[string]string

	// discovering serialises discover(). The ticker was its only caller until the OpenSandbox
	// API began asking for a pass right after it creates a sandbox; two passes interleaving
	// would each see the new unit as unknown and both bind its port.
	discovering sync.Mutex

	// refresher coalesces the API's Refresh calls - see refresh.go.
	refresher refresher

	// held are sandboxes paused on purpose through the API. Kept here rather than on the unit
	// because a hold must cover units the daemon has not discovered yet - after a restart, the
	// API re-asserts its holds before the first discovery pass has run.
	heldMu sync.RWMutex
	held   map[string]bool

	// life is run()'s context: what every listener lives as long as. Nil until run starts, for
	// a daemon a test builds as a literal and discovers by hand.
	life context.Context

	// pinned are sandboxes the reaper must leave alone - see pin.go.
	pinnedMu sync.RWMutex
	pinned   map[string]bool

	// scope is which sandboxes this daemon may touch at all - see scope.go. Empty is all.
	scope Scope

	// osbNoKey is --osb-insecure-no-key: serve the OpenSandbox API with no key at all. Only ever
	// typed, never defaulted - see osb/key.go for why loopback is not enough on its own.
	osbNoKey bool

	// vmWiden is --vm-egress-allow: private ranges a hosted filter (microVM or docker) may reach anyway.
	vmWiden []netip.Prefix

	// servesOSB is set when this daemon serves --osb-addr. An unscoped daemon without it leaves
	// containers the API created (label sbx.osb) to the daemon that does - see scope.go.
	servesOSB bool

	// deferred is the sandboxes this unscoped daemon leaves to a live --only daemon, by that
	// daemon's pid, under mu. Only so the hand-over is logged once each way - see noteDeferred.
	deferred map[string]int
}

// runServe is the daemon. One per machine, or one Deployment per cluster namespace: it
// fronts every sandbox's ports, so a second copy would fight the first for the listeners.
func Serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	kind := fs.String("provider", envOr("SBX_PROVIDER_KIND", "docker"), "docker | kubernetes | firecracker")
	socket := fs.String("socket", "", "docker endpoint; defaults to DOCKER_HOST, then the active docker context")
	namespace := fs.String("namespace", envOr("SBX_NAMESPACE", "sbx"), "kubernetes namespace")
	idle := fs.Duration("idle", 5*time.Minute, "sleep a service after this long with no bytes")
	ready := fs.Duration("ready", 90*time.Second, "give up waking a service after this long")
	refresh := fs.Duration("refresh", 15*time.Second, "how often to look for new or removed sandboxes")

	// Off unless asked for, and never inferred from the environment.
	//
	// An earlier draft defaulted this to :$PORT because that is what a PaaS provides. PORT is
	// exported in a great many developer shells, so that default would have opened a network
	// listener on a laptop by accident - or, with no token set, refused to start a daemon that
	// had worked yesterday. A deployment passes `--connect-addr :$PORT` itself, which is one
	// word in a manifest and cannot surprise anybody.
	connectAddr := fs.String("connect-addr", envOr("SBX_CONNECT_ADDR", ""), "serve the tunnel endpoint here (needs SBX_CONNECT_TOKEN); off unless set")

	// Carrying a port beside a workload, rather than managing anything.
	//
	// This is sbx in a container next to a database, on a platform that gives one HTTP port
	// and no container runtime. There is nothing to discover and nothing to wake - the
	// platform woke the container - so these ports skip the provider entirely and are the
	// only thing the tunnel will carry.
	front := fs.String("front", envOr("SBX_FRONT", ""), "carry these ports over the connect endpoint: 5432, db=5432,cache=6379, or db=10.0.4.7:3306 for a host this container can route to")
	behindProxy := fs.Bool("behind-proxy", false, "something in front of this terminates TLS, so a non-loopback address is safe")

	// The OpenSandbox lifecycle API. Off unless asked for, loopback unless keyed - see osb.
	// The key is never a flag default, because flag defaults are printed by --help.
	osbNoKey := fs.Bool("osb-insecure-no-key", false, "serve --osb-addr with no key at all (loopback only). Any container on a VM-backed engine can reach the host loopback, so this lets every sandbox drive the API")
	osbAddr := fs.String("osb-addr", envOr("SBX_OSB_ADDR", ""), "serve the OpenSandbox lifecycle API here, e.g. 127.0.0.1:8080; off unless set")
	osbKey := fs.String("osb-key", "", "require this OPEN-SANDBOX-API-KEY (default $SBX_OSB_KEY, else one generated into ~/.sbx/osb/key)")
	osbHostPaths := fs.String("osb-host-paths", envOr("SBX_OSB_HOST_PATHS", ""), "comma-separated host directories an OpenSandbox host volume may bind from; none unless set")

	var pools stringList
	fs.Var(&pools, "osb-pool", "keep warm OpenSandbox sandboxes of this image ready, IMAGE[=N] (default 8; repeatable; or $SBX_OSB_POOL, comma-separated): a matching create is answered from one in milliseconds")

	// What a microVM's egress filter may carry a guest to that it otherwise refuses as private
	// (RFC 1918, CGNAT, ULA, a host interface's subnet). The operator's, never a sandbox's: a
	// sandbox's policy cannot open any of it. Never the host itself, its loopback or a guest.
	vmEgressAllow := fs.String("vm-egress-allow", envOr("SBX_VM_EGRESS_ALLOW", ""), "comma-separated CIDRs an egress filter this daemon hosts (microVM, or docker on Linux) may reach although they are private or on a host subnet (e.g. 10.20.0.0/16 for a registry on the VPC); none unless set")

	osbNoJailer := fs.Bool("osb-insecure-no-jailer", false, "serve --osb-addr on --provider firecracker with SBX_FC_JAILER=off: every sandbox's VMM then runs as unconfined root, so a guest that escapes into it has this host")
	fcFirewall := fs.String("fc-firewall", envOr(fc.FirewallEnv, string(fc.FirewallManaged)), "managed: sbx closes this host to microVM guests and refuses a VM it cannot guard, and closes it to the docker egress bridges whose filter this daemon hosts; unmanaged: this host's own firewall does, and sbx writes no rule (the operator's responsibility, SECURITY.md)")
	poolFreeze := fs.Bool("osb-pool-freeze", false, "freeze --osb-pool members while they wait (no idle CPU), at the cost of a thaw per claim; on firecracker, keep members paused in RAM instead of asleep on disk (faster claim, costs their memory)")

	var only stringList
	fs.Var(&only, "only", "touch only sandboxes whose name starts with this prefix or matches this glob (repeatable, or comma-separated); default all")
	_ = fs.Parse(args)

	vmWiden, err := parseCIDRs(*vmEgressAllow)
	if err != nil {
		return fmt.Errorf("--vm-egress-allow: %w", err)
	}

	warnShadowedWiden(vmWiden)

	if len(only) == 0 {
		if v := os.Getenv("SBX_ONLY"); v != "" {
			only = stringList{v}
		}
	}

	// Comma-separated, as --only is: an image reference never contains a comma.
	if len(pools) == 0 {
		for _, v := range strings.Split(os.Getenv("SBX_OSB_POOL"), ",") {
			if v = strings.TrimSpace(v); v != "" {
				pools = append(pools, v)
			}
		}
	}

	scope, err := ParseScope(only)
	if err != nil {
		return err
	}

	if err := refuseOSBOnMicroVM(*kind, *osbAddr); err != nil {
		return err
	}

	if err := applyFCFirewall(*fcFirewall); err != nil {
		return err
	}

	if err := refuseOSBWithoutJailer(*kind, *osbAddr, *osbNoJailer); err != nil {
		return err
	}

	// One per machine. A second copy binds nothing - every listener fails with "address
	// already in use", logged once per port with no retry - while the process stays up
	// looking healthy, and on exit it removes the first daemon's presence record. That is a
	// normal accident: a supervised unit from deploy/ plus a manual `sbx serve &`, or two
	// terminal tabs.
	//
	// A scoped daemon is the exception, because it cannot fight: everything outside --only is
	// invisible to it, so the listeners it wants are not the ones the machine's daemon holds.
	// It also does not claim the machine's presence record below: it writes its own, carrying its
	// scope, which the CLI consults per sandbox - see Announce.
	if running, ok := Running(); ok && running.PID != os.Getpid() && len(scope) == 0 {
		return fmt.Errorf("sbx serve is already running (pid %d, since %s). One per machine - "+
			"it fronts every sandbox's ports.\n     Stop that one first, or leave it: it is "+
			"already serving everything this would.",
			running.PID, running.Since.Format("15:04:05"))
	}

	p, err := provider.For(*kind, *socket, *namespace)

	// A daemon that cannot reach its runtime exits - unless it was asked to serve the connect
	// endpoint, in which case it starts anyway and says so there. With --front there is nothing
	// it needed the runtime for in the first place.
	//
	// The two cases genuinely differ. On a laptop, failing fast is right: you typed a command,
	// you get the reason, you fix it. Deployed, exiting is the worst thing it can do - the
	// process vanishes, the platform's scale-to-zero never completes a wake, and the operator
	// gets a holding page forever with nothing to read. Measured on one managed platform: the deploy
	// reported active and the endpoint served the platform's "Starting up..." page for four
	// minutes, because there was nothing listening to say otherwise.
	//
	// So: listen, answer, and be honest about being useless. `/healthz` still answers because
	// the process IS alive - that is what liveness means - and `/v1/fleet` carries the reason.
	if err != nil && *connectAddr == "" {
		return err
	}

	fronts, ferr := parseFront(*front)
	if ferr != nil {
		return ferr
	}

	if len(fronts) > 0 && *connectAddr == "" {
		return errors.New("--front only means something with --connect-addr: it names what the " +
			"tunnel may carry, and without the tunnel nothing can ask for it")
	}

	var startupErr error

	if err != nil {
		startupErr = err

		logs.Default.Info("", "", "no container runtime: %v", err)
		logs.Default.Info("", "", "serving the connect endpoint anyway so the reason is reachable")
	}

	d := &daemon{
		provider:   p,
		startupErr: startupErr,
		fronted:    fronts,
		idle:       *idle,
		ready:      *ready,
		refresh:    *refresh,
		units:      map[string]*unit{},
		stop:       map[string]context.CancelFunc{},
		egress:     map[string]*egressProxy{},
		egressSeen: map[string]int64{},
		scope:      scope,
		osbNoKey:   *osbNoKey,
		vmWiden:    vmWiden,
	}

	api, osbLn, err := d.openSandboxAPI(*osbAddr, *osbKey, splitPaths(*osbHostPaths), scope, pools, *poolFreeze)
	if err != nil {
		return err
	}

	var connectSrv *http.Server

	if *connectAddr != "" {
		connectSrv, err = d.Connect(ConnectOptions{
			Addr:        *connectAddr,
			Token:       os.Getenv("SBX_CONNECT_TOKEN"),
			BehindProxy: *behindProxy,
		})
		if err != nil {
			return err
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Say so, in a file, so `sbx create` can tell "no daemon" from "the daemon has not
	// noticed this sandbox yet" - those need opposite advice.
	// Named even when there is no provider to ask: this path exists precisely because p is nil,
	// and a presence record that panics is worse than one that says "unknown".
	name := "none"
	if p != nil {
		name = p.Name()
	}

	defer Announce(name, scope)()

	logs.Default.Info("", "", "sbx %s · provider %s · idle %s · in-cluster %v · scope %s",
		logs.Version, name, d.idle, InCluster(), scope)

	if connectSrv != nil {
		logs.Default.Info("", "", "connect endpoint on %s", connectSrv.Addr)

		go func() {
			if err := connectSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logs.Default.Info("", "", "connect endpoint stopped: %v", err)
			}
		}()

		defer func() { _ = connectSrv.Close() }()
	}

	if api != nil {
		srv := &http.Server{Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second}

		logs.Default.Info("", "", "OpenSandbox API on http://%s/v1", osbLn.Addr())

		go func() {
			if err := srv.Serve(osbLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logs.Default.Error("", "", "OpenSandbox API stopped: %v", err)
			}
		}()

		go api.Run(ctx)

		defer func() {
			_ = srv.Close()
			api.Close()
		}()
	}

	if startupErr == nil {
		d.run(ctx)
	} else {
		// Nothing to discover and nothing to reap; just hold the endpoint open so the reason
		// stays readable until somebody fixes the deployment.
		<-ctx.Done()
	}

	// Deliberately does not sleep anything on the way out. The daemon dying is not a reason
	// to tear down a database somebody is mid-migration on.
	logs.Default.Info("", "", "stopped - sandboxes left as they are")

	return nil
}

func (d *daemon) run(ctx context.Context) {
	d.mu.Lock()
	d.life = ctx
	d.mu.Unlock()

	d.discover(ctx)

	go d.watchEgress(ctx)

	discovery := time.NewTicker(d.refresh)
	defer discovery.Stop()

	// The reaper decides every reapTick, whatever the windows are, so a unit sleeps within about a
	// second of its own window. It used to run every third of the shortest window in force (1s to
	// 30s): fixed at 30s a 5s window slept after 60, and even following the windows a 30s one
	// slept 37-40s after its last byte. A tick is decided in memory - see reapAsync and
	// BenchmarkReapTick - so running it every second costs nothing a slower one saved.
	reap := time.NewTicker(reapTick)
	defer reap.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-discovery.C:
			d.discover(ctx)
		case <-reap.C:
			// Not waited on: a stop can take docker's whole grace period, and this loop is the
			// clock every other unit's sleep and every discovery tick run on. See reapAsync.
			d.reapAsync(ctx)
		}
	}
}

// discover reconciles the live sandbox set with the units being served. New sandboxes get
// listeners; removed ones get theirs closed.
func (d *daemon) discover(ctx context.Context) {
	d.discovering.Lock()
	defer d.discovering.Unlock()

	found, err := d.provider.List(ctx, "")
	if err != nil {
		logs.Default.Error("", "", "discovery failed: %v", err)
		return
	}

	// Host state that drifts on its own - a microVM bridge's firewall rules after a reload.
	if m, ok := d.provider.(provider.Maintainer); ok {
		m.Maintain(ctx)
	}

	// Filtered here, once, so that nothing downstream - listeners, the reaper, the egress
	// filters, correctAwake - ever holds a unit outside --only, an API sandbox this daemon
	// does not own, or a sandbox a live --only daemon covers, to act on.
	//
	// The scoped daemons are read once per pass, not per unit: a pass sees one registry.
	claims := d.scopedClaims()

	if len(d.scope) > 0 || !d.servesOSB || len(claims) > 0 {
		in := found[:0:0]

		for _, f := range found {
			if d.adoptsGiven(f, claims) {
				in = append(in, f)
			}
		}

		found = in
	}

	// Reserve the label column before anything below logs into it.
	//
	// Without this the daemon printed every line with an unpadded label, so the message
	// started wherever the sandbox and service names happened to end and the left edge was
	// ragged for the whole run. `sbx logs` was the only caller of Align, which is why it
	// looked fine there and nowhere else.
	width := 0
	for _, f := range found {
		if w := len(f.Sandbox) + 1 + len(f.Service); w > width {
			width = w
		}
	}

	logs.Default.Align(width)

	seen := map[string]bool{}

	for _, f := range found {
		seen[f.Ref] = true

		d.mu.Lock()
		cur, known := d.units[f.Ref]
		d.mu.Unlock()

		// Same Ref, different thing: retire the old unit and serve this one as new. See replaced.
		if known && replaced(cur, f, legsOf(d.provider, f)) {
			logs.Default.Info(f.Sandbox, f.Service, "replaced under the same name - serving the new one")
			d.forget(f.Ref, cur)

			known = false
		}

		if known {
			d.correctAwake(f)

			continue
		}

		legs := legsOf(d.provider, f)
		if len(legs) == 0 {
			// A unit with nothing to front is not something to guess about: fronting the
			// wrong port would splice a caller into silence.
			logs.Default.Warn(f.Sandbox, f.Service, "no ports to front, skipping")
			continue
		}

		u := newUnit(f.Sandbox, f.Service, f.Ref, f.Instance, f.Ref, legs, f.Running)
		u.keepAwake, u.idle = idlePolicy(f.Idle)
		u.dependsOn = f.DependsOn
		u.egressGateway = f.EgressGateway
		u.peers = d.peersOf
		u.freezeOnIdle = f.OnIdle == spec.OnIdleFreeze
		u.frozen = f.Paused
		u.held.Store(d.isHeld(f.Sandbox))
		u.pinned.Store(d.isPinned(f.Sandbox))

		// The daemon's lifetime, not the caller's. discover is also run on behalf of a request
		// (Refresh, from the OpenSandbox API), and a listener derived from THAT context closed
		// when the request ended - leaving a registered unit with a dead port that no later tick
		// would rebind, because the unit was still "known".
		uctx, ucancel := context.WithCancel(d.lifetime(ctx))

		d.mu.Lock()
		d.units[f.Ref] = u
		d.stop[f.Ref] = ucancel
		d.mu.Unlock()

		for _, l := range legs {
			go func(u *unit, ref string, l leg) {
				err := u.serve(uctx, d.provider, l, d.ready)
				if err == nil || uctx.Err() != nil {
					return // shutting down, which is not a failure
				}

				logs.Default.Error(u.sandbox, u.service, "stopped serving :%d: %v", l.Listen, err)

				// Forget it, so the next discovery tick tries again.
				//
				// Without this the unit stays in d.units, discover() skips it forever as
				// already known, and the sandbox is unreachable for the life of a daemon that
				// is designed to run for weeks. The way in is ordinary: `sbx rm x` then a new
				// sandbox moments later reuses the freed slot, and its bind can land while the
				// old listener is still closing. One "address already in use" and that
				// sandbox was finished.
				d.forget(ref, u)
			}(u, f.Ref, l)
		}
	}

	d.mu.Lock()
	for ref, u := range d.units {
		if seen[ref] {
			continue
		}

		logs.Default.Info(u.sandbox, u.service, "gone")
		d.stop[ref]()
		delete(d.units, ref)
		delete(d.stop, ref)
	}
	d.mu.Unlock()

	// A sandbox with an egress allow-list gets a filtering proxy on its bridge gateway,
	// started here and torn down when the sandbox goes. Off the wake path.
	d.reconcileEgress(found)

	// Where that gateway is inside a VM, the filter is a container instead and its traffic is
	// invisible from here - so ask it, once a tick, when it last carried a permitted byte, and
	// stamp the sandbox if the answer moved. Same signal, fetched rather than observed.
	d.scrapeEgress(ctx, found)

	// A container filter replaced or restarted from an older copy is told the live policy
	// again. Only sandboxes somebody changed live are asked.
	d.syncEgress(ctx, found)

	// And every container filter is told the engine's doors as they are now, so a network another
	// sandbox created since it started is refused too (egressdoors.go).
	d.pushEgressDoors(ctx, found)
}

// correctAwake revokes a belief the provider contradicts.
//
// wake() returns immediately for a unit it thinks is already up, and that optimism is
// deliberate - the alternative is a probe on every connection to a service that is almost
// always running. For the unit a connection addressed it is also self-correcting: the dial
// straight afterwards fails, and handle() revokes and wakes properly.
//
// A dependency has no such correction. It is woken so that something else can reach it over
// the sandbox network, so nothing dials it from here, and a container stopped out of band -
// by `docker stop`, by a crash, by a docker daemon restart - would stay believed-awake
// indefinitely while being absent from the network's DNS. That is exactly the failure
// dependency-ordered wake exists to prevent, arrived at from the other side.
//
// One direction only. Marking a unit awake is wake()'s job, done under the lock that
// serialises it against sleep; a discovery tick asserting it from the side would make the
// word mean nothing. And a wake in flight is left alone: TryLock rather than Lock, because
// this runs on the discovery goroutine and must not wait behind a container start.
func (d *daemon) correctAwake(f provider.Unit) {
	if f.Running {
		return
	}

	// `sbx snapshot` pauses running services for the length of its copy and marks each pause
	// (internal/snapshotpause). That pause is not a freeze: the snapshot thaws it itself, and a
	// unit recorded frozen and asleep here would be a running container the daemon never
	// sleeps again. Left exactly as it is; the next tick after the thaw finds it running.
	if f.Paused && snapshotpause.Held(f.Ref) {
		return
	}

	d.mu.Lock()
	u := d.units[f.Ref]
	d.mu.Unlock()

	if u == nil {
		return
	}

	// Nothing to correct - every sleeping unit on every tick - costs nothing more than it did.
	if f.Paused == u.isFrozen() && !u.isAwake() {
		return
	}

	if !u.waking.TryLock() {
		return // a wake or a sleep is in progress; its own bookkeeping is the truth
	}
	defer u.waking.Unlock()

	// The listing may predate the lock, so it is asked again now that nothing can move the unit.
	//
	// Taking the lock proves no wake is in flight NOW, not that none finished after the listing
	// was taken. That gap is not hypothetical: a connection arriving during a stop wakes the unit
	// the moment the stop returns, and the discovery tick due during the stop listed the
	// container as exited just before. The wake finished (woke in 175ms), discover then applied
	// its 17ms-stale "not running", and the unit was marked asleep with its container up - where
	// the reaper, which only considers units it believes awake, never looked at it again. A
	// "idle": "3s" service stayed up for minutes.
	//
	// A listing only reaches here when it contradicts the daemon, so the second ask is rare.
	now, ok := d.relist(f)
	if !ok || now.Running {
		return
	}

	// Frozen or stopped decides which verb wakes it, and a pause done outside sbx (`docker
	// pause`) is otherwise invisible until a Start is refused. Synced whenever no wake is in
	// flight, awake or not - it is a fact about the container, not a belief about serving.
	u.setFrozen(now.Paused)

	if !u.isAwake() {
		return
	}

	u.setAwake(false)
	logs.Default.Info(u.sandbox, u.service, "was stopped outside sbx; will be started on demand")
}

// relist asks the provider for one unit's state now. ok is false if it could not say, which
// leaves the daemon's belief alone: a wrong "awake" is corrected by the next tick or the next
// dial, a wrong "asleep" is a running container nothing will ever sleep.
func (d *daemon) relist(f provider.Unit) (provider.Unit, bool) {
	ctx, cancel := context.WithTimeout(d.lifetime(context.Background()), 10*time.Second)
	defer cancel()

	units, err := d.provider.List(ctx, f.Sandbox)
	if err != nil {
		return provider.Unit{}, false
	}

	for _, u := range units {
		if u.Ref == f.Ref {
			return u, true
		}
	}

	return provider.Unit{}, false
}

// peersOf resolves service names to units within one sandbox.
//
// Within one, deliberately: a service name is unique inside a sandbox and nowhere else, so
// resolving across them would wake a stranger's database because it is also called mysql.
// A name that resolves to nothing is skipped rather than erroring - a dependency on a service
// that is optional, or not created, should not make the sandbox unwakeable.
func (d *daemon) peersOf(sandbox string, services []string) []*unit {
	d.mu.Lock()
	defer d.mu.Unlock()

	out := make([]*unit, 0, len(services))

	for _, want := range services {
		for _, u := range d.units {
			if u.sandbox == sandbox && u.service == want {
				out = append(out, u)

				break
			}
		}
	}

	return out
}

// forget drops a unit so the next discovery tick can rebuild it.
//
// It drops the unit only if `want` is still the registered one. A unit has one goroutine per
// leg, they can fail together, and a later tick may already have rebuilt the unit by the time
// the second one gets here - without this check that second goroutine would delete a healthy
// replacement it knows nothing about, and the sandbox would go dark for a tick for no reason.
func (d *daemon) forget(ref string, want *unit) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.units[ref] != want {
		return
	}

	if cancel, ok := d.stop[ref]; ok {
		cancel()
	}

	delete(d.units, ref)
	delete(d.stop, ref)
}

// replaced reports that the unit served under a Ref is no longer the one the provider lists.
//
// A Ref alone cannot say. On docker it is the container's name, derived from the sandbox and
// service, so `sbx rm x && sbx create x` between two ticks hands discover the identical Ref for a
// new container on a new slot. Treated as known, the old unit kept the old slot's ports - the
// new ones printed by `sbx env` had nothing listening - and its idle timer later stopped the new
// container by name. The instance (a container ID, a VM's id) changes on recreate; where a
// provider reports none, the ports it is fronted on still do.
func replaced(cur *unit, f provider.Unit, legs []leg) bool {
	if cur.instance != "" && f.Instance != "" && cur.instance != f.Instance {
		return true
	}

	if len(legs) == 0 {
		// Nothing to front is not evidence of a replacement; the new-unit path skips it anyway.
		return false
	}

	if len(cur.legs) != len(legs) {
		return true
	}

	for i := range legs {
		if cur.legs[i].Listen != legs[i].Listen {
			return true
		}
	}

	return false
}

// reapTick is how often the reaper decides. A tick reads each unit's last-byte clock and asks the
// provider nothing for a unit that has served; so a unit sleeps at most one tick after its window.
const reapTick = time.Second

// healthEvery is how often the reaper asks the provider whether a unit that has never served is
// healthy yet (sleepable): a third of its window, 1s to 30s - the cadence the whole reaper used to
// run at, kept for the one per-unit call a tick can make, so a hundred containers stuck unhealthy
// are not inspected every second.
func healthEvery(idle time.Duration) time.Duration {
	every := idle / 3

	if every < time.Second {
		every = time.Second
	}

	if every > 30*time.Second {
		every = 30 * time.Second
	}

	return every
}

// legsOf builds the legs a unit is fronted on. A provider that reaches its workloads other than
// by TCP (provider.GuestDialer) supplies the dialer here; every other provider - docker,
// kubernetes - gets the TCP path it always had.
func legsOf(p provider.Provider, u provider.Unit) []leg {
	n := min(len(u.Listen), len(u.Upstream))

	gd, _ := p.(provider.GuestDialer)

	legs := make([]leg, 0, n)
	for i := range n {
		// Resolved here, once, rather than on every connection through it.
		lg := leg{Listen: u.Listen[i], Upstream: u.Upstream[i]}

		if gd != nil {
			if dial, ok := gd.GuestDialer(u.Sandbox, u.Service, u.Upstream[i].Port); ok && dial != nil {
				lg.dialer = dial
			}
		}

		// A leg with a dialer has no TCP address to pin.
		if lg.dialer == nil {
			lg.resolve()
		}

		legs = append(legs, lg)
	}

	return legs
}

// reap sleeps every unit that has been quiet for longer than the idle window, and returns once
// those sleeps have finished. The daemon's own loop uses reapAsync and does not wait.
func (d *daemon) reap(ctx context.Context) { d.reapAsync(ctx).Wait() }

// reapAsync decides which units are due and starts their sleeps, each on its own goroutine, and
// returns without waiting for any of them.
//
// Deciding stays on the caller's goroutine, in step with discovery; only the stop moves off it.
// A stop is not quick: docker waits out a 10s grace for a workload that ignores SIGTERM (a
// busybox `sh -c` loop does), and run inline it held this loop - the reaper's clock and the
// discovery tick - for all ten. A service with "idle": "3s" then slept 14s after its last byte,
// three runs out of three, and every other due service waited behind it.
//
// A unit already being stopped is skipped rather than stopped twice: its sleep holds the wake
// lock for the whole stop, so a second one would only queue behind it and then find the unit
// asleep.
func (d *daemon) reapAsync(ctx context.Context) *sync.WaitGroup {
	var wg sync.WaitGroup

	d.mu.Lock()
	units := make([]*unit, 0, len(d.units))

	for _, u := range d.units {
		units = append(units, u)
	}
	d.mu.Unlock()

	// What an awake service still needs, so the reaper does not take it away.
	//
	// A dependency is used over the sandbox's own network, which the daemon is not on: the
	// dependent dials it directly, so not one of those bytes reaches a proxy leg and the
	// dependency's idle clock runs out while it is in constant use. Sleeping it removes its
	// name from the network's DNS and the dependent dies on `no such host` - the same failure
	// dependency-ordered wake exists to prevent, arriving from the other side. Measured on a
	// two-service sandbox: a continuously-served `app` lost four dials to `db` every fifteen
	// seconds, indefinitely, while `sbx list` still called db awake.
	//
	// A stack therefore sleeps from the top down: dependents idle out first, and their
	// datastores become eligible on a later tick. That is a tick or two slower than sleeping
	// everything at once and it is the only order that is ever correct.
	//
	// A depends_on cycle leaves both members awake. wakeAll breaks a cycle rather than hanging;
	// here the conservative direction is the other one, because holding memory is recoverable
	// and cutting a live dependency is not.
	needed := make(map[string]bool, len(units))

	for _, u := range units {
		// Mid-stop counts as awake here. sleep() marks a unit asleep the moment it starts, and
		// the stop can take ten seconds; a dependent shutting down gracefully may still be
		// flushing to its database, so the database waits for the stop to finish - the
		// top-down order the inline reaper got for free by blocking.
		if !u.isAwake() && !u.stopping.Load() {
			continue
		}

		for _, dep := range u.dependsOn {
			needed[u.sandbox+"\x00"+dep] = true
		}
	}

	for _, u := range units {
		if u.keepAwake || u.pinned.Load() {
			continue // an agent may be working inside it with no traffic through the proxy
		}

		if needed[u.sandbox+"\x00"+u.service] {
			continue
		}

		window := d.idle
		if u.idle > 0 {
			window = u.idle
		}

		// In memory for every unit, every tick: the provider is asked only by sleepable, only
		// for a unit that has never served, and only every healthEvery(window).
		if !u.isAwake() || !u.sleepable(ctx, d.provider, healthEvery(window)) || u.idleFor() < window {
			continue
		}

		// Mid-snapshot: stopping or freezing it under the copy would leave the belief wrong
		// again once the snapshot thaws it. Its idle clock keeps running; the next tick decides.
		// Asked only of a unit that is due - it reads a file.
		if snapshotpause.Held(u.ref) {
			continue
		}

		if !u.stopping.CompareAndSwap(false, true) {
			continue // already on its way down
		}

		wg.Add(1)

		go func(u *unit, window time.Duration) {
			defer wg.Done()
			defer u.stopping.Store(false)

			u.sleep(ctx, d.provider, window)
		}(u, window)
	}

	return &wg
}

// parseFront reads --front: "5432", "5432,6379", "db=5432,cache=6379", or "db=10.0.4.7:3306".
//
// A bare port is loopback beside this process. A host:port is somewhere this container can
// route to and the caller cannot - the platform-managed database on a private address is the
// case that motivated it. See SECURITY.md: naming a host widens what the connect token gates.
//
// A name is optional and only ever cosmetic - it is what the fleet listing calls the port, so
// that somebody running two of these can tell them apart. The port is the part that matters,
// because it is the allow-list: the tunnel carries these and refuses everything else, which is
// what keeps a connect endpoint from being an open proxy into whatever the container can reach.
func parseFront(spec string) (map[int]fronted, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}

	out := map[int]fronted{}

	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		name, portText, named := strings.Cut(part, "=")
		if !named {
			name, portText = "", part
		}

		// Either a bare port, which is loopback beside this process, or host:port, which is
		// somewhere else this container can route to. The second form is what makes this
		// useful on a managed platform: its database is at a private address the container
		// reaches and you do not, so `db=10.0.4.7:3306` turns "only from inside" into a
		// local port. IPv6 needs brackets, which is what SplitHostPort expects anyway.
		host, portText := "", strings.TrimSpace(portText)

		if h, p, err := net.SplitHostPort(portText); err == nil {
			host, portText = h, p
		}

		port, err := strconv.Atoi(strings.TrimSpace(portText))
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("--front %q: %q is not a port", spec, portText)
		}

		if name = strings.TrimSpace(name); name == "" {
			name = "port-" + portText
		}

		// Keyed by port, so two entries on the same port are one entry - and if they name
		// different hosts, that is a spec that cannot mean both. Refuse rather than let the
		// map order decide which database you connect to.
		if prev, clash := out[port]; clash && prev.host != host {
			return nil, fmt.Errorf("--front %q: port %d is given twice, for %q and %q - "+
				"a local port can only carry one of them", spec, port,
				hostOr(prev.host), hostOr(host))
		}

		out[port] = fronted{name: name, port: port, host: host}
	}

	return out, nil
}

// hostOr names a front target in an error, where empty means loopback.
func hostOr(h string) string {
	if h == "" {
		return "127.0.0.1"
	}

	return h
}

// lifetime is the context listeners are opened under: the daemon's own once run has started,
// the caller's before that (a test driving discover directly owns the lifetime itself).
func (d *daemon) lifetime(caller context.Context) context.Context {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.life != nil {
		return d.life
	}

	return caller
}

// hasNetAdmin is hostcap.NetAdmin, a variable so a test can say what this process may do.
var hasNetAdmin = hostcap.NetAdmin

// applyFCFirewall carries --fc-firewall to the firecracker provider, which reads it from
// SBX_FC_FIREWALL wherever it is made - here, and in every CLI process.
func applyFCFirewall(mode string) error {
	if _, err := fc.FirewallFromEnv(func(string) string { return mode }); err != nil {
		return fmt.Errorf("--fc-firewall: %w", err)
	}

	return os.Setenv(fc.FirewallEnv, mode)
}

// refuseOSBWithoutJailer stops the OpenSandbox API serving microVMs whose VMMs are unconfined
// root: it hands VMs to callers it does not otherwise trust, and with SBX_FC_JAILER=off a guest
// that escapes into its VMM has the host. --osb-insecure-no-jailer says, by name, that the
// operator accepts that.
func refuseOSBWithoutJailer(kind, osbAddr string, insecure bool) error {
	if osbAddr == "" || (kind != "firecracker" && kind != "fc") {
		return nil
	}

	jail, err := fc.JailFromEnv(os.Getenv)
	if err != nil {
		return err
	}

	if jail == nil && !insecure {
		return fmt.Errorf("--osb-addr with --provider firecracker and %s=off: every sandbox's VMM would run "+
			"as unconfined root. Turn the jailer back on, or pass --osb-insecure-no-jailer to accept that "+
			"(SECURITY.md)", fc.JailerEnv)
	}

	return nil
}

// refuseOSBOnMicroVM stops this daemon serving `--provider firecracker --osb-addr` where the VMs
// run in a helper VM: this process cannot run one, so every create would fail, and a listener that
// can only refuse is worse than no listener. The CLI routes that command line to fchost.ServeMain
// instead, which serves the API from the daemon inside the helper VM. On a Linux host that runs Firecracker
// directly the API serves microVMs (the provider RunsAgent), and nothing is refused here. A host
// that cannot run Firecracker at all is refused with its own reason (hostcap.Decision).
func refuseOSBOnMicroVM(kind, osbAddr string) error {
	if osbAddr == "" || (kind != "firecracker" && kind != "fc") {
		return nil
	}

	switch d := provider.DecideHost(); d.Backend {
	case hostcap.Direct:
		if !hasNetAdmin() {
			return errors.New("--osb-addr with --provider firecracker runs as root (or with CAP_NET_ADMIN): " +
				"every sandbox is a tap on a bridge the daemon makes, guarded by iptables rules it " +
				"writes, and this process may do none of that, so every create would fail on its tap. " +
				"Run `sudo sbx serve --provider firecracker --osb-addr ...` (SECURITY.md says what that means)")
		}

		return nil
	case hostcap.HelperVM:
		return provider.ErrOSBOnFirecracker
	default:
		// No helper VM is involved: the host cannot run Firecracker at all, and saying why is
		// the host's reason, not the helper VM's.
		why := d.Reason
		if d.Next != "" {
			why += " - " + d.Next
		}

		return fmt.Errorf("--osb-addr with --provider firecracker: firecracker cannot run on this host: %s", why)
	}
}
