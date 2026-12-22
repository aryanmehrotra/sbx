package daemon

import (
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aryanmehrotra/sbx/internal/provider"
)

// The check is in front of the filter a reconcile actually starts. Needs a second loopback
// address outside the gateway's /24, which Linux has and macOS does not.
func TestTheFilterAReconcileStartsRefusesAClientOffItsBridge(t *testing.T) {
	const outside = "127.0.9.9"

	probe, err := net.Listen("tcp", net.JoinHostPort(outside, "0"))
	if err != nil {
		t.Skipf("no %s on this machine: %v", outside, err)
	}

	_ = probe.Close()

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()

	d := &daemon{egress: map[string]*egressProxy{}, egressPort: port, egressDir: t.TempDir(),
		egressGuard: testGuard(&ipt{}, nil)} // never this machine's firewall
	d.reconcileEgress([]provider.Unit{{Sandbox: "sb", Service: "a", EgressGateway: "127.0.0.1"}})

	t.Cleanup(func() {
		for _, p := range d.egress {
			_ = p.ln.Close()
		}
	})

	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(outside)}, Timeout: 5 * time.Second}
	client := &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}, Timeout: 10 * time.Second}

	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)

	// The filter has 403s of its own, so the status alone would not show which one answered.
	if !strings.Contains(string(body), "serves only its own sandbox") {
		t.Fatalf("a client off the bridge got %d %q", resp.StatusCode, body)
	}
}
