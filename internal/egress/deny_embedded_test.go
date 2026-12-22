package egress

import (
	"context"
	"net/netip"
	"testing"
)

// A NAT64 or 6to4 gateway dials the IPv4 address inside, so a deny rule for it holds there too,
// with no Refuse at all: the container filter has none.
func TestADenyRuleCoversTheIPv4InsideANAT64Or6to4Address(t *testing.T) {
	f := New(nil)
	if err := f.SetPolicy(Policy{DefaultAction: ActionAllow,
		Egress: []Rule{{Action: ActionDeny, Target: "203.0.113.0/24"}}}); err != nil {
		t.Fatal(err)
	}

	for a, permitted := range map[string]bool{
		"64:ff9b::cb00:7109": false, // NAT64 of 203.0.113.9
		"2002:cb00:7109::1":  false, // 6to4 of it
		"64:ff9b::c633:6409": true,  // of 198.51.100.9
		"203.0.113.9":        false,
	} {
		if got := f.Permits("[" + a + "]:443"); got != permitted {
			t.Errorf("Permits(%s) = %v, want %v", a, got, permitted)
		}

		if _, err := f.admit(context.Background(), a); (err == nil) != permitted {
			t.Errorf("admit(%s) = %v, want permitted=%v", a, err, permitted)
		}

		f.Resolve = func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(a)}, nil
		}

		if _, err := f.admit(context.Background(), "name.example"); (err == nil) != permitted {
			t.Errorf("admit of a name resolving to %s = %v, want permitted=%v", a, err, permitted)
		}
	}
}

// Deny only: an IPv6 rule that allows the form is not undone by a default of deny for the IPv4.
func TestAnAllowedNAT64AddressIsNotShutByTheIPv4Default(t *testing.T) {
	f := New(nil)
	if err := f.SetPolicy(Policy{DefaultAction: ActionDeny,
		Egress: []Rule{{Action: ActionAllow, Target: "64:ff9b::/96"}}}); err != nil {
		t.Fatal(err)
	}

	if !f.Permits("[64:ff9b::cb00:7109]:443") {
		t.Error("an allowed IPv6 address was refused")
	}
}
