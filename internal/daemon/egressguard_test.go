package daemon

import (
	"net/netip"
	"testing"
)

// A docker sandbox's hosted filter refuses what its microVM sibling refuses: an allowed name
// that resolves into a private range, CGNAT, another sandbox's bridge or this host is dialled by
// the daemon, so no sandbox policy may open it. Measured on v0.18.0 before this: an allowed
// *.sslip.io name for the VM's own 172.31.0.123 was dialled and answered.
func TestADockerSandboxFilterRefusesPrivateAndHostAddresses(t *testing.T) {
	refuse := hostedRefuse("", nil)

	for _, a := range []string{
		"10.0.0.5", "172.31.0.123", "172.17.0.1", "192.168.1.1", "100.64.0.1",
		"198.18.144.1", "198.19.3.1", "127.0.0.1", "169.254.169.254", "fd00::1", "::1",
	} {
		if !refuse(netip.MustParseAddr(a)) {
			t.Errorf("%s: dialled, want refused", a)
		}
	}

	for _, a := range []string{"1.1.1.1", "93.184.215.14", "2606:4700:4700::1111"} {
		if refuse(netip.MustParseAddr(a)) {
			t.Errorf("%s: refused, want dialled (a public address)", a)
		}
	}
}

// The operator, and only the operator, widens it: --vm-egress-allow opens a private range to
// every filter this daemon hosts, docker's included, but never the host itself.
func TestTheOperatorWidensADockerFilterButNeverOpensTheHost(t *testing.T) {
	refuse := hostedRefuse("", []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")})

	if refuse(netip.MustParseAddr("10.20.1.5")) {
		t.Error("10.20.1.5 is inside --vm-egress-allow and was refused")
	}

	if !refuse(netip.MustParseAddr("10.21.1.5")) {
		t.Error("10.21.1.5 is outside --vm-egress-allow and was dialled")
	}

	if !refuse(netip.MustParseAddr("127.0.0.1")) {
		t.Error("loopback must stay refused whatever the operator widens")
	}
}

// A microVM's filter keeps its own plan.
func TestAMicroVMFilterStillRefusesItsPlan(t *testing.T) {
	if !hostedRefuse("sbxfc3", nil)(netip.MustParseAddr("10.231.3.1")) {
		t.Error("a microVM filter must refuse its own plan")
	}
}
