package egress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// A zone makes netip.Prefix.Contains false, so a zoned literal walked past the private ranges,
// the host check and the deny CIDRs, and the kernel dialled it all the same.
func TestAZonedAddressLiteralIsRefusedOnEveryMethod(t *testing.T) {
	const zoned = "fd00:ec2::254%eth0"

	open := NewPolicy(Policy{DefaultAction: ActionAllow})
	denying := New(nil)
	if err := denying.SetPolicy(Policy{DefaultAction: ActionAllow, Egress: []Rule{{Action: ActionDeny, Target: "fd00::/8"}}}); err != nil {
		t.Fatal(err)
	}

	private := NewPolicy(Policy{DefaultAction: ActionAllow})
	private.Refuse = vmRefuse(fakeAddrs(), nil, vmPlan)

	for name, f := range map[string]*Filter{"no refuse func": open, "deny CIDR": denying, "private": private} {
		if f.Permits("[" + zoned + "]:80") {
			t.Errorf("%s: Permits(%s) = true", name, zoned)
		}

		if _, err := f.admit(context.Background(), zoned); err == nil {
			t.Errorf("%s: admit(%s) let it through", name, zoned)
		}

		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodConnect} {
			var r *http.Request
			if method == http.MethodConnect {
				r = httptest.NewRequest(method, "http://placeholder", nil)
				r.Host = "[" + zoned + "]:443"
			} else {
				r = httptest.NewRequest(method, "http://[fd00:ec2::254%25eth0]/latest", strings.NewReader("x"))
			}

			// Cancelled, so that a request the filter wrongly admits fails at once instead of
			// dialling.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			w := httptest.NewRecorder()
			f.ServeHTTP(w, r.WithContext(ctx))

			if w.Code != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d %q, want 403", name, method, zoned, w.Code, strings.TrimSpace(w.Body.String()))
			}
		}
	}
}

func TestPrivateCoversTheCloudPlatformAddressesAndEmbeddedIPv4(t *testing.T) {
	filter := func(widen ...netip.Prefix) *Filter {
		f := NewPolicy(Policy{DefaultAction: ActionAllow})
		f.Refuse = vmRefuse(fakeAddrs("203.0.113.9"), widen, vmPlan)

		return f
	}

	for a, permitted := range map[string]bool{
		"168.63.129.16":        false, // Azure's platform address
		"168.63.129.17":        true,
		"192.0.0.192":          false, // Oracle Cloud's metadata
		"64:ff9b:1::1":         false,
		"64:ff9b::a9fe:a9fe":   false, // NAT64 of 169.254.169.254
		"64:ff9b::7f00:1":      false, // of 127.0.0.1
		"64:ff9b::a00:5":       false, // of 10.0.0.5
		"64:ff9b::cb00:7109":   false, // of the host's own 203.0.113.9
		"64:ff9b::101:101":     true,  // of 1.1.1.1
		"2002:a00:5::1":        false, // 6to4 of 10.0.0.5
		"2002:a9fe:a9fe::1":    false,
		"2002:101:101::1":      true,
		"2606:4700:4700::1111": true,
	} {
		if got := filter().Permits(a); got != permitted {
			t.Errorf("Permits(%s) = %v, want %v", a, got, permitted)
		}
	}

	// The operator widens by the IPv4 range, and it then holds through a translator too; the host
	// stays closed however wide it is, and an IPv6-only widen opens no IPv4 range through NAT64.
	wide := filter(netip.MustParsePrefix("10.0.0.0/8"))
	if !wide.Permits("10.0.0.5") || !wide.Permits("64:ff9b::a00:5") {
		t.Error("--vm-egress-allow 10.0.0.0/8 did not open 10.0.0.5")
	}

	v6 := filter(netip.MustParsePrefix("::/0"))
	if v6.Permits("64:ff9b::a00:5") || v6.Permits("64:ff9b::7f00:1") {
		t.Error("an IPv6 widen opened an IPv4 range through NAT64")
	}
}
