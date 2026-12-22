package provider

import (
	"context"
	"testing"
	"time"
)

// A wake waits on the guard check before a start: it runs under the caller's context, and for
// less than an install may take.
func TestTheGuardCheckBeforeAStartIsBoundedByTheCaller(t *testing.T) {
	old := ensureStartGuard
	t.Cleanup(func() { ensureStartGuard = old })

	var got context.Context

	var left time.Duration

	ensureStartGuard = func(ctx context.Context, _ string, _ bool) {
		got = ctx

		if at, ok := ctx.Deadline(); ok {
			left = time.Until(at)
		}
	}

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), startKey{}, true))
	cancel()

	guardBeforeStart(ctx, container{Labels: map[string]string{labelEgressDenyGateway: "198.18.4.1"}})

	if got == nil || got.Value(startKey{}) == nil || got.Err() == nil {
		t.Fatal("the check does not run under the caller's context")
	}

	if left > 5*time.Second {
		t.Fatalf("the check may take %v", left)
	}

	guardBeforeStart(context.Background(), container{Labels: map[string]string{labelEgressDenyGateway: "198.18.4.1"}})

	if left <= 0 || left > 5*time.Second {
		t.Fatalf("deadline in %v, want at most 5s", left)
	}
}

type startKey struct{}
