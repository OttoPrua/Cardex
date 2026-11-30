package host

import (
	"errors"
	"os"
)

func markSingleShotCloseOnExec(*os.File) {}

func singleShotParentGroup(int) (int, error) { return 0, errors.New("unsupported platform") }
func leaveSingleShotGroup(int, int) error    { return errors.New("unsupported platform") }
func killSingleShotOwnedGroup(int)           {}
func killSingleShotOwnGroup()                {}

func singleShotOwnedGroupAlive(int) bool { return false }

func singleShotMonotonicTick() int64 { return 0 }
