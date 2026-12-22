package fc

import (
	"context"
	"slices"
	"testing"
)

// However far a rewrite of a live chain gets, the chain is the new one's own first rules and then
// a DROP: never a rule that lets traffic by ahead of the drops that belong above it.
func TestEveryStateOfARewriteIsASafePrefixThenDrop(t *testing.T) {
	bridges := map[string]Bridge{
		"docker filtered": EgressBridge{Iface: "br-a", GW: "198.18.5.1"},
		"docker deny":     EgressBridge{Iface: "br-a", GW: "198.18.5.1", NoDoor: true, Fresh: true},
		"microVM":         Addr{Slot: 5},
	}

	stale := map[string]func([]string) []string{
		"first rule missing": func(r []string) []string { return r[1:] },
		"reversed":           func(r []string) []string { slices.Reverse(r); return r },
	}

	for name, a := range bridges {
		for how, spoil := range stale {
			t.Run(name+"/"+how, func(t *testing.T) {
				tables := newFakeTables()
				g := tables.guard()

				if err := g.Install(context.Background(), a); err != nil {
					t.Fatal(err)
				}

				want, start := map[string][]string{}, map[string][]string{}

				for _, k := range []string{a.Chain(), "mangle/" + a.Chain()} {
					want[k] = slices.Clone(tables.chains[k])
					tables.chains[k] = spoil(slices.Clone(want[k]))
					start[k] = slices.Clone(tables.chains[k])
				}

				seen := map[string]int{}
				g.Run = func(ctx context.Context, args ...string) (string, error) {
					out, err := tables.run(ctx, args...)

					for k, w := range want {
						got := tables.chains[k]
						if slices.Equal(got, start[k]) || slices.Equal(got, w) {
							continue
						}

						seen[k]++

						drop := slices.Index(got, "-j DROP")
						if drop < 0 || drop >= len(w) || !slices.Equal(got[:drop], w[:drop]) {
							t.Errorf("%s after %q: %q is not a prefix of %q then DROP", k, args, got, w)
						}
					}

					return out, err
				}

				if _, err := g.Ensure(context.Background(), a); err != nil {
					t.Fatal(err)
				}

				for k, w := range want {
					if !slices.Equal(tables.chains[k], w) || seen[k] < len(w) {
						t.Errorf("%s = %q after %d partial states, want %q", k, tables.chains[k], seen[k], w)
					}
				}
			})
		}
	}
}
