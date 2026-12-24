//go:build windows

package loop

import (
	"os/exec"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/proc"
)

func prepareAcceptanceCmdGroup(cmd *exec.Cmd) {
	proc.NewGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// This kills the live-parent tree via taskkill /T /F. Containing
		// grandchildren orphaned after their parent exits requires Job Objects (CX-17).
		return host.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
	}
}
