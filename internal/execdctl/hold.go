package execdctl

// EnvHold set to HoldSignal makes execd serve its API and wait for SIGUSR2 before it starts the
// entrypoint. Whoever must check the sandbox first releases it from the host: nothing from the
// image has run, so nothing inside can release itself.
const (
	EnvHold    = "SBX_EXECD_HOLD"
	HoldSignal = "signal"
)
