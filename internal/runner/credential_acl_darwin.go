package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

var credentialACLTimeout = 5 * time.Second
var credentialACLCommand = exec.CommandContext

func verifyCredentialACL(path string, before os.FileInfo) error {
	// Darwin named ACL entries can authorize access independently of mode bits.
	// Ask the system tool for metadata only; never read the value into argv.
	ctx, cancel := context.WithTimeout(context.Background(), credentialACLTimeout)
	defer cancel()
	cmd := credentialACLCommand(ctx, "/bin/ls", "-lde", path)
	cmd.Env = []string{"LC_ALL=C"}
	metadata, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("credential file ACL verification timed out")
		}
		return errors.New("credential file ACL cannot be verified or has additional access entries")
	}
	after, statErr := os.Lstat(path)
	if statErr != nil || !os.SameFile(before, after) ||
		len(strings.Split(strings.TrimSuffix(string(metadata), "\n"), "\n")) != 1 {
		return errors.New("credential file ACL cannot be verified or has additional access entries")
	}
	return nil
}
