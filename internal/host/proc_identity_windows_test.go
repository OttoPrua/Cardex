//go:build windows

package host

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/proc"
)

const windowsJobParentEnv = "CARDEX_TEST_JOB_PARENT"

func TestWindowsJobParentHelper(t *testing.T) {
	if os.Getenv(windowsJobParentEnv) != "1" {
		return
	}
	// Let the test decide whether to attach the parent before it spawns.
	if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestProcIdentitySleepHelper$")
	child.Env = append(os.Environ(), procIdentitySleepEnv+"=1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, child.Process.Pid)
	if err := child.Process.Release(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func startWindowsJobParent(t *testing.T) (*exec.Cmd, io.WriteCloser, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsJobParentHelper$")
	cmd.Env = append(os.Environ(), windowsJobParentEnv+"=1")
	proc.NewGroup(cmd)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = input.Close()
		_ = stopDirectProcess(cmd.Process)
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	})
	return cmd, input, bufio.NewReader(output)
}

func spawnWindowsJobChild(t *testing.T, input io.Writer, output io.Reader) int {
	t.Helper()
	if _, err := input.Write([]byte("s")); err != nil {
		t.Fatal(err)
	}
	var pid int
	if _, err := fmt.Fscan(output, &pid); err != nil || pid <= 1 {
		t.Fatalf("could not read child PID: %d, %v", pid, err)
	}
	child, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stopDirectProcess(child)
		_ = child.Release()
	})
	return pid
}

func TestReconcileWindowsNativeOwnedJobSurvivesRecycledLeaderPID(t *testing.T) {
	ctx := context.Background()
	const attemptID = "att-win-native-job-recycled"
	home, db, dir := seedProcIdentityAttempt(t, attemptID, 1, time.Now().UTC().Add(-time.Minute))
	root, input, output := startWindowsJobParent(t)
	if err := persistExecutorGroup(dir, root.Process.Pid); err != nil {
		t.Fatal(err)
	}
	_, owned := lookupTrackedExecutor(root.Process.Pid)
	t.Cleanup(func() {
		_, _ = terminateOwnedJob(owned.JobName)
		forgetTrackedExecutor(owned.PID, owned)
	})
	childPID := spawnWindowsJobChild(t, input, output)
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := root.Wait(); err != nil {
		t.Fatal(err)
	}
	if state, err := queryOwnedJob(owned.JobName); state != ownedJobAlive || err != nil {
		t.Fatalf("expected an active descendant after root exit: state=%v err=%v", state, err)
	}

	// Represent the recycled numeric PID with a live unrelated process. Its
	// real job is independent of the old root and its actual descendant.
	other := startProcIdentitySleeper(t)
	otherID, err := captureProcessIdentity(other.pid)
	if err != nil {
		t.Fatal(err)
	}
	otherID.JobName, _, err = joinGroupWithIdentity(otherID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		other.kill()
		jobsMu.Lock()
		job := namedJobs[otherID.JobName]
		jobsMu.Unlock()
		releaseNamedJob(otherID.JobName, job)
	})
	previous := readProcessStartID
	readProcessStartID = func(pid int) (string, error) {
		if pid == owned.PID {
			return otherID.StartID, nil
		}
		return osProcessStartID(pid)
	}
	t.Cleanup(func() { readProcessStartID = previous })

	markers := seedAttemptResources(t, home, attemptID, dir)
	if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wrong := *owned
	wrong.JobName = otherID.JobName
	if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), wrong); err != nil {
		t.Fatal(err)
	}
	if got := killGroupVerified(wrong.PID, &wrong, false); got.outcome != killRefusedUnverifiable {
		t.Fatalf("mismatched real job was accepted: %+v", got)
	}
	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatal(err)
	}
	attempt, err := db.GetAttempt(ctx, attemptID)
	if err != nil || !LiveHost(attempt) || !processAlive(other.pid) || !processAlive(childPID) {
		t.Fatalf("mismatched job changed custody: attempt=%+v err=%v", attempt, err)
	}
	assertResourcesPreserved(t, markers)

	if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), *owned); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatal(err)
	}
	attempt, err = db.GetAttempt(ctx, attemptID)
	if err != nil || attempt.EndedAt.IsZero() || processAlive(childPID) || !processAlive(other.pid) {
		t.Fatalf("deadline did not terminate only the owned job: attempt=%+v err=%v", attempt, err)
	}
	if state, err := queryOwnedJob(otherID.JobName); state != ownedJobAlive || err != nil {
		t.Fatalf("unrelated job did not survive: state=%v err=%v", state, err)
	}
	assertResourcesCleaned(t, markers)
}

func TestWindowsJobAttachFailureDoesNotConfirmGroupExit(t *testing.T) {
	ctx := context.Background()
	const attemptID = "att-win-native-job-attach-failed"
	home, db, dir := seedProcIdentityAttempt(t, attemptID, 1, time.Now().UTC().Add(-time.Minute))
	markers := seedAttemptResources(t, home, attemptID, dir)
	root, input, output := startWindowsJobParent(t)
	childPID := spawnWindowsJobChild(t, input, output)

	prev := attachExecutorJob
	attachExecutorJob = func(processIdentity) (string, func(), error) {
		return "", nil, errors.New("injected job attach failure")
	}
	t.Cleanup(func() { attachExecutorJob = prev })
	err := persistExecutorGroup(dir, root.Process.Pid)
	if !errors.Is(err, errExecutorJobUnconfirmed) || !abortExecutorStart(dir, root.Process, err) {
		t.Fatalf("attach failure did not hold the attempt: %v", err)
	}
	_ = root.Wait()

	recorded, state, diag := loadRecordedIdentity(filepath.Join(dir, executorIdentityName), root.Process.Pid)
	if state != identityFileValid || recorded.JobName != "" {
		t.Fatalf("missing unattached root identity: state=%v diagnostic=%q", state, diag)
	}
	if got := killGroupVerified(recorded.PID, recorded, false); got.outcome != killRefusedUnverifiable {
		t.Fatalf("root exit reported as group exit: %+v", got)
	}
	if waitGroupGoneVerified(recorded.PID, recorded, time.Millisecond) {
		t.Fatal("wait reported the group gone after only the root exited")
	}
	if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatal(err)
	}
	attempt, err := db.GetAttempt(ctx, attemptID)
	if err != nil || !LiveHost(attempt) || !processAlive(childPID) {
		t.Fatalf("unattached descendant lost custody: attempt=%+v err=%v", attempt, err)
	}
	assertResourcesPreserved(t, markers)
}
