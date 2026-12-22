package daemon

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/logs"
	"github.com/aryanmehrotra/sbx/internal/provider"
)

const passGW = "198.18.9.1"

var (
	filtered = []provider.Unit{{Sandbox: "sb", EgressGateway: passGW}}
	denied   = []provider.Unit{{Sandbox: "sb", EgressDenyGateway: passGW}}
)

func runPass(d *daemon, ctx context.Context, units []provider.Unit, now time.Time) {
	d.mu.Lock()
	ops := d.planEgressGuards(units, now)
	d.mu.Unlock()

	for _, op := range ops {
		op(ctx)
	}
}

func rulesMade(cmds []string) []string {
	return slices.DeleteFunc(slices.Clone(cmds), func(c string) bool {
		f := strings.Fields(c)
		return !slices.Contains(f, "-N") && !slices.Contains(f, "-I") && !slices.Contains(f, "-A")
	})
}

// A bridge that went before it was ever guarded is forgotten without an install and without the
// warning that the host is open. One that is only missing from a pass is still retried.
func TestAGoneNeverGuardedBridgeIsNotInstalled(t *testing.T) {
	for name, gone := range map[string]bool{"gone": true, "missing from a pass": false} {
		var buf strings.Builder

		prev := logs.Default.SetOutput(&buf)

		ifaces := map[string]string{passGW: "br-a"}
		i := &ipt{fail: "-I INPUT"}
		d := &daemon{egressGuard: testGuard(i, ifaces)}
		now := time.Now()

		runPass(d, context.Background(), filtered, now) // fails: never guarded

		if gone {
			delete(ifaces, passGW)
		}

		i.cmds, i.fail = nil, ""
		buf.Reset()

		runPass(d, context.Background(), nil, now.Add(time.Minute))

		logs.Default.SetOutput(prev)

		if made := rulesMade(i.cmds); gone == (len(made) > 0) {
			t.Errorf("%s: rules made %q", name, made)
		}

		if gone && strings.Contains(buf.String(), "open") {
			t.Errorf("%s: logged %q", name, buf.String())
		}
	}
}

func TestASuccessfulEnsureForgetsTheLastWarning(t *testing.T) {
	d := &daemon{egressGuard: testGuard(&ipt{}, map[string]string{passGW: "br-a"})}
	d.guardWarnChanged(passGW, "could not be checked")

	d.ensureEgressGuard(context.Background(), "sb", fc.EgressBridge{Iface: "br-a", GW: passGW}, nil)

	if !d.guardWarnChanged(passGW, "could not be checked") {
		t.Error("the same failure after a success would not be logged")
	}
}

// One deadline covers the pass, and what it left no time for is done by the next one.
func TestAPassOutOfTimeRunsNothingAndRetries(t *testing.T) {
	i := &ipt{}
	d := &daemon{egressGuard: testGuard(i, map[string]string{passGW: "br-a"})}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	now := time.Now()
	runPass(d, ctx, filtered, now)

	if len(i.cmds) != 0 {
		t.Fatalf("ran with no time left: %q", i.cmds)
	}

	runPass(d, context.Background(), filtered, now.Add(time.Second))

	if len(rulesMade(i.cmds)) == 0 {
		t.Fatal("the next pass did not install the guard")
	}
}

// A new network on a gateway the daemon still tracks takes the door its units want now, not the
// old bridge's, even with the old chain's port still there.
func TestANewNetworkOnATrackedGatewayGetsNoOldDoor(t *testing.T) {
	ifaces := map[string]string{passGW: "br-old"}
	i := &ipt{}
	g := testGuard(i, ifaces)
	stale := false
	g.Run = func(ctx context.Context, args ...string) (string, error) {
		if stale && slices.Contains(args, "-C") && slices.Contains(args, "--dport") {
			return "", nil // the old bridge's port, still in the chain
		}

		return i.run(ctx, args...)
	}

	d := &daemon{egressGuard: g}
	now := time.Now()

	runPass(d, context.Background(), filtered, now)

	ifaces[passGW], stale, i.cmds = "br-new", true, nil

	runPass(d, context.Background(), denied, now.Add(time.Minute))

	made := rulesMade(i.cmds)
	if len(made) == 0 {
		t.Fatal("the new bridge was not guarded")
	}

	for _, c := range made {
		if strings.Contains(c, "--dport") {
			t.Errorf("a door was opened on a bridge with no filter: %q", c)
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.guards[passGW].door {
		t.Error("the old bridge's door is still wanted")
	}
}

// With no unit to say what a replaced network wants, it is guarded closed, and the filtered
// service that turns up later gets its port.
func TestAReplacedNetworkNobodyAsksForIsClosedUntilAFilterReturns(t *testing.T) {
	ifaces := map[string]string{passGW: "br-old"}
	i := &ipt{}
	g := testGuard(i, ifaces)
	stale := false
	g.Run = func(ctx context.Context, args ...string) (string, error) {
		if stale && slices.Contains(args, "-C") && slices.Contains(args, "--dport") {
			return "", nil // the old bridge's port, still in the chain
		}

		return i.run(ctx, args...)
	}
	d := &daemon{egressGuard: g}
	now := time.Now()
	doors := func() (n int) {
		for _, c := range rulesMade(i.cmds) {
			if strings.Contains(c, "--dport") {
				n++
			}
		}

		return n
	}

	runPass(d, context.Background(), filtered, now)

	ifaces[passGW], stale, i.cmds = "br-new", true, nil

	runPass(d, context.Background(), nil, now.Add(time.Minute))

	if len(rulesMade(i.cmds)) == 0 || doors() != 0 {
		t.Fatalf("the replaced bridge was guarded with %q", rulesMade(i.cmds))
	}

	stale, i.cmds = false, nil

	runPass(d, context.Background(), filtered, now.Add(2*time.Minute))

	if doors() == 0 {
		t.Fatalf("the filtered service got no port: %q", i.cmds)
	}
}

// A check the pass's deadline cuts short is done again at the usual interval, not on every pass.
// An install cut short says the host may be open; a repair check does not.
func TestACheckCutShortRetriesAndDoesNotCallTheHostOpen(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		var buf strings.Builder

		prev := logs.Default.SetOutput(&buf)

		i := &ipt{}
		g := testGuard(i, map[string]string{passGW: "br-a"})
		d := &daemon{egressGuard: g}
		now := time.Now()

		if guarded {
			runPass(d, context.Background(), filtered, now)
		}

		ctx, cancel := context.WithCancel(context.Background())
		g.Run = func(context.Context, ...string) (string, error) {
			cancel() // the deadline passes during this command

			return "", context.Canceled
		}

		buf.Reset()
		d.egressSwept = now.Add(time.Minute) // no sweep, so the deadline lands in the guard's own work
		runPass(d, ctx, filtered, now.Add(time.Minute))
		logs.Default.SetOutput(prev)

		if !d.guards[passGW].checked.Equal(now.Add(time.Minute)) {
			t.Errorf("guarded=%v: retried off the usual interval", guarded)
		}

		if out := buf.String(); !strings.Contains(out, "in time") || strings.Contains(out, "may be open") == guarded {
			t.Errorf("guarded=%v: logged %q", guarded, out)
		}
	}
}

func TestAWideningOfSbxsOwnAddressesIsWarnedOfOnce(t *testing.T) {
	for cidr, warned := range map[string]bool{"10.0.0.0/8": true, "198.19.0.0/24": true, "10.20.0.0/16": false} {
		var buf strings.Builder

		prev := logs.Default.SetOutput(&buf)

		warnShadowedWiden([]netip.Prefix{netip.MustParsePrefix(cidr)})
		logs.Default.SetOutput(prev)

		if got := strings.Count(buf.String(), "never opened"); (got == 1) != warned || got > 1 {
			t.Errorf("%s: logged %q", cidr, buf.String())
		}
	}
}

// The sweep runs after the installs, so a slow one cannot keep a bridge from being guarded.
func TestTheSweepRunsAfterTheInstalls(t *testing.T) {
	i := &ipt{}
	d := &daemon{egressGuard: testGuard(i, map[string]string{passGW: "br-a"})}
	runPass(d, context.Background(), filtered, time.Now())

	hook := slices.IndexFunc(i.cmds, func(c string) bool { return strings.HasPrefix(c, "-I INPUT") })
	sweep := slices.Index(i.cmds[hook+1:], "-S") // the listing of every rule is the sweep's last look

	if hook < 0 || sweep < 0 || i.cmds[0] == "-S" {
		t.Fatalf("the sweep did not come after the install: %q", i.cmds)
	}
}

// Another process that already guarded a replaced network keeps the port it opened there, though
// this daemon sees no unit of it.
func TestAReplacedNetworkAlreadyGuardedKeepsItsPort(t *testing.T) {
	ifaces := map[string]string{passGW: "br-old"}
	i := &ipt{}
	g := testGuard(i, ifaces)
	other := false
	g.Run = func(ctx context.Context, args ...string) (string, error) {
		check := slices.Contains(args, "-C")
		if other && check && (slices.Contains(args, "--dport") || slices.Contains(args, "br-new")) {
			return "", nil // the other process's port, and its hook on the new interface
		}

		return i.run(ctx, args...)
	}
	d := &daemon{egressGuard: g}
	now := time.Now()

	runPass(d, context.Background(), filtered, now)

	ifaces[passGW], other, i.cmds = "br-new", true, nil

	runPass(d, context.Background(), nil, now.Add(time.Minute))

	if !slices.ContainsFunc(rulesMade(i.cmds), func(c string) bool { return strings.Contains(c, "--dport") }) {
		t.Fatalf("the port was closed: %q", rulesMade(i.cmds))
	}
}
