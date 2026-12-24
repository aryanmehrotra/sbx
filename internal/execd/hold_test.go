//go:build unix

package execd

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/aryanmehrotra/sbx/internal/execdctl"
)

// Held, the entrypoint does not exist until SIGUSR2: the host checks the sandbox first.
func TestAHeldEntrypointStartsOnlyWhenReleased(t *testing.T) {
	addr, marker := freeAddr(t), filepath.Join(t.TempDir(), "started")
	cmd, stderr := startExecd(t, []string{execdctl.EnvHold + "=" + execdctl.HoldSignal, EnvGraceShutdown + "=0s"},
		"--addr", addr, "--", "sh", "-c", "env | grep -q ^SBX_EXECD_HOLD && exit 9; touch "+marker+"; exit 7")

	waitServing(t, addr)
	time.Sleep(300 * time.Millisecond)

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the entrypoint ran before it was released")
	}

	if err := cmd.Process.Signal(syscall.SIGUSR2); err != nil {
		t.Fatal(err)
	}

	if code := waitExit(t, cmd, 20*time.Second); code != 7 {
		t.Fatalf("exit %d, want 7; stderr:\n%s", code, stderr)
	}
}

func TestAHeldEntrypointThatIsStoppedNeverRuns(t *testing.T) {
	addr, marker := freeAddr(t), filepath.Join(t.TempDir(), "started")
	cmd, _ := startExecd(t, []string{execdctl.EnvHold + "=" + execdctl.HoldSignal},
		"--addr", addr, "--", "touch", marker)

	waitServing(t, addr)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	if code := waitExit(t, cmd, 20*time.Second); code != 143 {
		t.Fatalf("exit %d, want 143", code)
	}

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the entrypoint ran")
	}
}
