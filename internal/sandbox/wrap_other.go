//go:build !darwin

package sandbox

import (
	"fmt"
	"os/exec"
)

var osErrNil = fmt.Errorf("sandbox: nil command")

func wrapOSScoped(cmd *exec.Cmd, scope Scope) (*exec.Cmd, error) {
	return Skip(cmd)
}
