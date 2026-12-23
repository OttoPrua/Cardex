//go:build windows

package loop

import (
	"os/exec"
	"time"

	"github.com/OttoPrua/Cardex/internal/proc"
)

func prepareAcceptanceCmdGroup(cmd *exec.Cmd) {
	proc.NewGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
}
