//go:build !linux

package fc

import "context"

// HostLock is a no-op off Linux: the docker egress guard writes iptables rules, which exist only
// there, so there is nothing for two processes to race on.
func HostLock(context.Context) (func(), error) { return func() {}, nil }
