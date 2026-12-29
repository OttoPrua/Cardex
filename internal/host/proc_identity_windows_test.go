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
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/pty"
	"github.com/OttoPrua/Cardex/internal/store"
	"golang.org/x/sys/windows"
)

const (
	windowsJobParentEnv    = "CARDEX_TEST_JOB_PARENT"
	windowsJobImmediateEnv = "CARDEX_TEST_JOB_PARENT_IMMEDIATE"
	windowsJobPIDFileEnv   = "CARDEX_TEST_JOB_PARENT_PID_FILE"
)

func TestWindowsRecycledPIDWithQueryOnlyAccess(t *testing.T) {
	child := startProcIdentitySleeper(t)
	current, err := captureProcessIdentity(child.pid)
	if err != nil {
		t.Fatal(err)
	}
	// Enforce the access check independently of the runner's privileges.
	// Allowed requests still use real Windows process handles.

	var observedAccess []uint32
	prevOpen := openWindowsProcess
	openWindowsProcess = func(desiredAccess uint32, inheritHandle bool, processID uint32) (windows.Handle, error) {
		if processID == uint32(child.pid) {
			observedAccess = append(observedAccess, desiredAccess)
			if desiredAccess != windows.PROCESS_QUERY_LIMITED_INFORMATION {
				return 0, windows.ERROR_ACCESS_DENIED
			}
		}
		return prevOpen(desiredAccess, inheritHandle, processID)
	}
	t.Cleanup(func() { openWindowsProcess = prevOpen })

	stale := current
	stale.StartID = "windows:1"
	bound, status, got, err := osBindVerifiedProcess(stale)
	if bound != nil {
		defer bound.Close()
	}
	if bound != nil || status != identityMismatch || got != current.StartID || err != nil {
		t.Fatalf("checking stale identity: handle=%v status=%v identity=%q err=%v", bound, status, got, err)
	}
	if len(observedAccess) != 1 || observedAccess[0] != windows.PROCESS_QUERY_LIMITED_INFORMATION {
		t.Fatalf("osBindVerifiedProcess(stale) requested access %#x, want [%#x]", observedAccess, uint32(windows.PROCESS_QUERY_LIMITED_INFORMATION))
	}

	// Verify matching identity also works with a real query-only handle
	// (GetProcessTimes + GetExitCodeProcess).
	liveBound, status, got, err := osBindVerifiedProcess(current)
	if liveBound != nil {
		defer liveBound.Close()
	}
	if liveBound == nil || status != identityMatch || got != current.StartID || err != nil {
		t.Fatalf("checking live identity: handle=%v status=%v identity=%q err=%v", liveBound, status, got, err)
	}
	if len(observedAccess) != 2 || observedAccess[1] != windows.PROCESS_QUERY_LIMITED_INFORMATION {
		t.Fatalf("osBindVerifiedProcess(current) requested access %#x, want second call %#x", observedAccess, uint32(windows.PROCESS_QUERY_LIMITED_INFORMATION))
	}

	// Verify osProcessStartID also requests only PROCESS_QUERY_LIMITED_INFORMATION.
	gotStartID, err := osProcessStartID(child.pid)
	if err != nil || gotStartID != current.StartID {
		t.Fatalf("osProcessStartID(%d) = (%q, %v), want (%q, nil)", child.pid, gotStartID, err, current.StartID)
	}
	if len(observedAccess) != 3 || observedAccess[2] != windows.PROCESS_QUERY_LIMITED_INFORMATION {
		t.Fatalf("osProcessStartID requested access %#x, want third call %#x", observedAccess, uint32(windows.PROCESS_QUERY_LIMITED_INFORMATION))
	}

	// Verify ERROR_ACCESS_DENIED on PROCESS_QUERY_LIMITED_INFORMATION maps to EPERM.
	openWindowsProcess = func(desiredAccess uint32, inheritHandle bool, processID uint32) (windows.Handle, error) {
		if processID == uint32(child.pid) {
			return 0, windows.ERROR_ACCESS_DENIED
		}
		return prevOpen(desiredAccess, inheritHandle, processID)
	}
	deniedBound, status, got, err := osBindVerifiedProcess(stale)
	if deniedBound != nil {
		deniedBound.Close()
	}
	if deniedBound != nil || status != identityUnverifiable || got != "" || !errors.Is(err, syscall.EPERM) {
		t.Fatalf("denied query-only open: handle=%v status=%v identity=%q err=%v, want EPERM", deniedBound, status, got, err)
	}
}

func init() {
	RetainExecutorJobForTest = func(t *testing.T, attemptDir string, pid int) {
		t.Helper()
		id, state, diagnostic := loadRecordedIdentity(filepath.Join(attemptDir, executorIdentityName), pid)
		if state != identityFileValid || id.JobName == "" {
			t.Fatalf("executor Job identity missing: state=%v diagnostic=%q", state, diagnostic)
		}
		// Open the actual Job while the host still holds its handle. Reconcile
		// can then open the same Job by its recorded name after the host dies.
		job, err := openJobByName(id.JobName, jobObjectQueryAccess|jobObjectTerminateAccess)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = windows.TerminateJobObject(job, 1)
			_ = windows.CloseHandle(job)
		})
	}
}

func TestWindowsJobParentHelper(t *testing.T) {
	if os.Getenv(windowsJobParentEnv) != "1" {
		return
	}
	immediate := os.Getenv(windowsJobImmediateEnv) == "1"
	// Let the test decide whether to attach the parent before it spawns.
	if !immediate {
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
	}
	child := exec.Command(os.Args[0], "-test.run=^TestProcIdentitySleepHelper$")
	child.Env = append(os.Environ(), procIdentitySleepEnv+"=1")
	proc.Detach(child)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv(windowsJobPIDFileEnv); path != "" {
		if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n", child.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		fmt.Fprintln(os.Stdout, child.Process.Pid)
	}
	if err := child.Process.Release(); err != nil {
		t.Fatal(err)
	}
	if immediate {
		_, _ = io.ReadFull(os.Stdin, make([]byte, 1))
		return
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
	ownWindowsJobTestChild(t, pid)
	return pid
}

func readWindowsJobPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			var pid int
			if _, scanErr := fmt.Sscan(string(data), &pid); scanErr == nil && pid > 1 {
				return pid
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for immediate grandchild PID file %q", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func ownWindowsJobTestChild(t *testing.T, pid int) {
	t.Helper()
	child, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stopDirectProcess(child)
		_ = child.Release()
	})
}

func TestWindowsJobHostHelper(t *testing.T) {
	mode := os.Getenv("CARDEX_TEST_JOB_HOST")
	if mode != "1" && mode != "clean" {
		return
	}
	commands := bufio.NewReader(os.Stdin)
	path, err := commands.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if mode == "clean" {
		runCleanWindowsExecutor(t, strings.TrimSuffix(path, "\n"))
		return // Exit without finalizing the attempt in SQLite.
	}
	root, input, output := startWindowsJobParent(t)
	executor, err := persistExecutorGroup(strings.TrimSuffix(path, "\n"), root.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(executor.release)
	childPID := spawnWindowsJobChild(t, input, output)
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := root.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(os.Stdout, childPID); err != nil {
		t.Fatal(err)
	}
	if _, err := commands.ReadByte(); err != nil {
		t.Fatal(err)
	}
	// Simulate host loss after the parent test has a cleanup handle for the
	// descendant. The OS closes this host's Job handle as part of its exit.
	os.Exit(0)
}

func startWindowsJobHost(t *testing.T, ctx context.Context, mode string) (*exec.Cmd, io.WriteCloser, io.Reader) {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsJobHostHelper$")
	cmd.Env = append(os.Environ(), "CARDEX_TEST_JOB_HOST="+mode)
	cmd.Stderr = os.Stderr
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
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	})
	return cmd, input, output
}

func TestReconcileWindowsHostExitPreservesLiveDescendant(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd, input, output := startWindowsJobHost(t, ctx, "1")
	const attemptID = "att-win-host-exit"
	home, db, dir := seedProcIdentityAttempt(t, attemptID, cmd.Process.Pid, time.Now().UTC().Add(-time.Minute))
	markers := seedAttemptResources(t, home, attemptID, dir)
	if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("2h\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(input, dir); err != nil {
		t.Fatal(err)
	}
	var childPID int
	if _, err := fmt.Fscan(bufio.NewReader(output), &childPID); err != nil || childPID <= 1 {
		t.Fatalf("could not read descendant PID: %d, %v", childPID, err)
	}
	ownWindowsJobTestChild(t, childPID)
	if _, err := input.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if state, diag := hostProcessAlive(dir, cmd.Process.Pid); state != hostExited && state != hostRecycled {
		t.Fatalf("lost host was not recognized as exited: state=%v diagnostic=%q", state, diag)
	}
	if _, err := os.Stat(filepath.Join(dir, executorExitedName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abrupt host exit must not leave a drain proof: %v", err)
	}
	if _, state, reason, detail, _, legacy := executorGroupAlive(dir); state != executorUnverifiable || reason != "job_unverifiable" || legacy {
		t.Fatalf("lost Job with a live descendant: state=%v reason=%q detail=%q legacy=%v", state, reason, detail, legacy)
	}
	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatal(err)
	}
	a, err := db.GetAttempt(ctx, attemptID)
	if err != nil || !LiveHost(a) || !a.EndedAt.IsZero() || !processAlive(childPID) {
		t.Fatalf("reconcile lost custody of the live descendant: attempt=%+v err=%v", a, err)
	}
	assertResourcesPreserved(t, markers)

	// A normal descendant exit on the same boot cannot be inferred from the
	// missing Job name. A proven reboot provides independent evidence.
	child, err := os.FindProcess(childPID)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Release()
	if err := stopDirectProcess(child); err != nil {
		t.Fatal(err)
	}
	if _, err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatal(err)
	}
	a, err = db.GetAttempt(ctx, attemptID)
	if err != nil || !LiveHost(a) {
		t.Fatalf("missing same-boot Job was treated as an exit: attempt=%+v err=%v", a, err)
	}

	path := filepath.Join(dir, executorIdentityName)
	recorded, state, diag := loadRecordedIdentity(path, 0)
	if state != identityFileValid || recorded.WindowsUptime <= 0 {
		t.Fatalf("missing Windows uptime in executor identity: state=%v diagnostic=%q", state, diag)
	}
	other := startProcIdentitySleeper(t)
	// Simulate a reboot to a lower uptime and reuse of the leader PID.
	recorded.WindowsUptime = osWindowsUptime() + time.Hour
	recorded.PID = other.pid
	recorded.JobName = windowsExecutorJobName(*recorded)
	if err := persistProcessIdentityFile(path, *recorded); err != nil {
		t.Fatal(err)
	}
	if err := persistGroupFile(filepath.Join(dir, executorGroupName), other.pid); err != nil {
		t.Fatal(err)
	}
	assertNoWindowsPIDTermination(t)
	previousTerminate := terminateOwnedJobHook
	terminateOwnedJobHook = func(name string) (ownedJobState, error) {
		t.Errorf("unexpected Job termination after reboot: %q", name)
		return ownedJobUnverifiable, errors.New("unexpected termination")
	}
	t.Cleanup(func() { terminateOwnedJobHook = previousTerminate })
	if got := killGroupVerified(other.pid, recorded, false); got.outcome != killCompleted {
		t.Fatalf("prior-boot Job required a deadline signal: %+v", got)
	}
	if !waitGroupGoneVerified(other.pid, recorded, time.Millisecond) {
		t.Fatal("prior-boot Job blocked group wait")
	}
	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatal(err)
	}
	a, err = db.GetAttempt(ctx, attemptID)
	if err != nil || LiveHost(a) || a.EndedAt.IsZero() || !processAlive(other.pid) {
		t.Fatalf("prior-boot attempt not settled safely: attempt=%+v err=%v", a, err)
	}
	events, err := db.ListEventsLookup(ctx, store.EventLookup{
		Entity: "attempt:" + attemptID,
		Types:  []string{"host_lost"},
	})
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one host_lost event, got %d: %v", len(events), err)
	}
	assertResourcesCleaned(t, markers)
}

func TestReconcileWindowsMissingJobNamePreservesExecutorTree(t *testing.T) {
	ctx := context.Background()
	const attemptID = "att-win-missing-job"
	home, db, dir := seedProcIdentityAttempt(t, attemptID, 1, time.Now().UTC().Add(-time.Minute))
	root, input, output := startWindowsJobParent(t)
	executor, err := persistExecutorGroup(dir, root.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(executor.release)
	childPID := spawnWindowsJobChild(t, input, output)
	id := executor.identity
	// Close the only named handle, as the OS does when the host exits.
	jobsMu.Lock()
	job := namedJobs[id.JobName]
	delete(namedJobs, id.JobName)
	jobsMu.Unlock()
	if job == 0 {
		t.Fatal("host did not retain a job handle")
	}
	if err := windows.CloseHandle(job); err != nil {
		t.Fatal(err)
	}
	if state, err := queryOwnedJob(id.JobName); state != ownedJobUnverifiable || !errors.Is(err, errOwnedJobNameMissing) {
		t.Fatalf("closed job name: state=%v err=%v", state, err)
	}
	markers := seedAttemptResources(t, home, attemptID, dir)
	reconcile := func(duration string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte(duration+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileWithStore(ctx, db, home); err != nil {
			t.Fatal(err)
		}
		a, err := db.GetAttempt(ctx, attemptID)
		if err != nil || !LiveHost(a) || !a.EndedAt.IsZero() {
			t.Fatalf("reconcile settled an unverified tree: %+v, %v", a, err)
		}
		if !processAlive(childPID) {
			t.Fatal("orphanable child was terminated")
		}
		assertResourcesPreserved(t, markers)
	}
	reconcile("2h")
	reconcile("1ms")
	res := killGroupVerified(id.PID, id, false)
	if res.outcome != killRefusedUnverifiable || !strings.Contains(res.diagnostic, "still matches") || !processAlive(id.PID) {
		t.Fatalf("deadline did not preserve the verified root: %+v", res)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := root.Wait(); err != nil {
		t.Fatal(err)
	}
	reconcile("1ms")
}

func TestReconcileWindowsNativeOwnedJobSurvivesRecycledLeaderPID(t *testing.T) {
	ctx := context.Background()
	const attemptID = "att-win-native-job-recycled"
	home, db, dir := seedProcIdentityAttempt(t, attemptID, 1, time.Now().UTC().Add(-time.Minute))
	root, input, output := startWindowsJobParent(t)
	executor, err := persistExecutorGroup(dir, root.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	owned := executor.identity
	t.Cleanup(func() {
		_, _ = terminateOwnedJob(owned.JobName)
		executor.release()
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
	executor, err := persistExecutorGroup(dir, root.Process.Pid)
	if !errors.Is(err, errExecutorJobUnconfirmed) || !executor.abortStart(root.Process, err) {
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

func TestWindowsOwnedJobGoneDoesNotRequeryNumericPID(t *testing.T) {
	ctx := context.Background()
	const attemptID = "att-win-owned-job-gone-no-pid-requery"
	other := startProcIdentitySleeper(t)
	home, db, dir := seedProcIdentityAttempt(t, attemptID, 1, time.Now().UTC().Add(-time.Minute))
	markers := seedAttemptResources(t, home, attemptID, dir)
	if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("2h\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	execID := processIdentity{
		PID:           other.pid,
		StartID:       "windows:100",
		WindowsUptime: osWindowsUptime(),
	}
	execID.JobName = windowsExecutorJobName(execID)
	if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), execID); err != nil {
		t.Fatal(err)
	}
	if err := persistGroupFile(filepath.Join(dir, executorGroupName), execID.PID); err != nil {
		t.Fatal(err)
	}

	prevQuery := queryOwnedJobHook
	queryOwnedJobHook = func(name string) (ownedJobState, error) {
		if name != execID.JobName {
			t.Fatalf("unexpected job query %q", name)
		}
		return ownedJobGone, nil
	}
	t.Cleanup(func() { queryOwnedJobHook = prevQuery })

	var pidQueries int
	prevRead := readProcessStartID
	readProcessStartID = func(pid int) (string, error) {
		pidQueries++
		return "", syscall.EPERM
	}
	t.Cleanup(func() { readProcessStartID = prevRead })
	assertNoWindowsPIDTermination(t)

	state, _, _, legacy := executorGroupLiveness(dir, execID.PID, &execID, identityFileValid, "")
	if state != executorGone || legacy {
		t.Fatalf("executorGroupLiveness = (%v, legacy=%v), want (executorGone, false)", state, legacy)
	}
	if makeGroupAliveCheck(&execID)(execID.PID) {
		t.Fatal("makeGroupAliveCheck treated ownedJobGone as alive")
	}
	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatal(err)
	}
	if pidQueries != 0 {
		t.Fatalf("ownedJobGone re-queried numeric PID %d times", pidQueries)
	}
	attempt, err := db.GetAttempt(ctx, attemptID)
	if err != nil || LiveHost(attempt) || attempt.EndedAt.IsZero() || !processAlive(other.pid) {
		t.Fatalf("ownedJobGone attempt not settled cleanly: attempt=%+v err=%v", attempt, err)
	}
	assertResourcesCleaned(t, markers)
}

func TestWindowsPTYGoalStopsOwnedJobAfterLeaderExit(t *testing.T) {
	root, input, output := startWindowsJobParent(t)
	executor, err := persistExecutorGroup(t.TempDir(), root.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = terminateOwnedJob(executor.identity.JobName)
		executor.release()
	})
	childPID := spawnWindowsJobChild(t, input, output)
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := root.Wait(); err != nil {
		t.Fatal(err)
	}
	if state, err := queryOwnedJob(executor.identity.JobName); state != ownedJobAlive || err != nil {
		t.Fatalf("expected an active orphan before goal shutdown: state=%v err=%v", state, err)
	}
	other := startProcIdentitySleeper(t)
	otherID, err := captureProcessIdentity(other.pid)
	if err != nil {
		t.Fatal(err)
	}
	prevRead := readProcessStartID
	readProcessStartID = func(pid int) (string, error) {
		if pid == root.Process.Pid {
			return otherID.StartID, nil
		}
		return osProcessStartID(pid)
	}
	t.Cleanup(func() { readProcessStartID = prevRead })
	assertNoWindowsPIDTermination(t)

	stop, killed, fired := executor.arm(context.Background(), root.Process.Pid, postKillWaitBound, nil)
	defer stop()
	executor.stopPTYGoal(root.Process.Pid)
	result := executor.waitCopy(nil, stop, killed, root.Process.Pid)
	if fired.Load() || result.unreapedGroup || processAlive(childPID) || !processAlive(other.pid) {
		t.Fatalf("goal shutdown did not stop only the owned descendants: %+v", result)
	}
	assertWindowsJobReleased(t, executor.identity.JobName)
}

func TestWindowsExecutorStartAbortTerminatesAndReleasesOwnedJob(t *testing.T) {
	for _, blockedFile := range []string{executorIdentityName, executorGroupName} {
		t.Run(blockedFile, func(t *testing.T) {
			const attemptID = "att-win-start-abort"
			home, db, dir := seedProcIdentityAttempt(t, attemptID, 1, time.Now().UTC())
			if err := os.Mkdir(filepath.Join(dir, blockedFile), 0o755); err != nil {
				t.Fatal(err)
			}
			root, input, output := startWindowsJobParent(t)
			var childPID int
			previousAttach := attachExecutorJob
			attachExecutorJob = func(id processIdentity) (string, func(), error) {
				name, release, err := previousAttach(id)
				if err == nil {
					t.Cleanup(func() {
						_, _ = terminateOwnedJob(name)
						release()
					})
					childPID = spawnWindowsJobChild(t, input, output)
				}
				return name, release, err
			}
			t.Cleanup(func() { attachExecutorJob = previousAttach })
			assertNoWindowsPIDTermination(t)

			executor, err := persistExecutorGroup(dir, root.Process.Pid)
			if err == nil || executor.identity == nil || executor.identity.JobName == "" || childPID <= 1 {
				t.Fatalf("expected persistence failure after attaching root and descendant: %v", err)
			}
			if executor.abortStart(root.Process, err) {
				t.Fatal("could not confirm exit of the owned Job")
			}
			_ = root.Wait()
			if processAlive(childPID) {
				t.Fatal("owned Job descendant survived start abort")
			}
			assertWindowsJobReleased(t, executor.identity.JobName)
			if blockedFile != executorGroupName {
				return
			}

			// The host published the identity but lost its SQLite claim
			// update after aborting the start. No PGID file is available.
			id := *executor.identity
			if id.WindowsUptime <= 0 || executorFromPreviousWindowsBoot(id) || !hasExecutorExitProof(dir, id) {
				t.Fatalf("missing same-boot drain proof after start abort: %+v", id)
			}
			if state, err := osQueryOwnedJob(id.JobName); state != ownedJobUnverifiable || !errors.Is(err, errOwnedJobNameMissing) {
				t.Fatalf("expected missing Job after start abort: state=%v err=%v", state, err)
			}
			if pid, state, _, detail, _, legacy := executorGroupAlive(dir); pid != id.PID || state != executorGone || legacy {
				t.Fatalf("aborted executor: pid=%d state=%v detail=%q legacy=%v", pid, state, detail, legacy)
			}
			ctx := context.Background()
			if err := ReconcileWithStore(ctx, db, home); err != nil {
				t.Fatal(err)
			}
			if a, err := db.GetAttempt(ctx, attemptID); err != nil || LiveHost(a) || a.EndedAt.IsZero() {
				t.Fatalf("aborted executor did not settle: attempt=%+v err=%v", a, err)
			}
		})
	}
}

func TestWindowsJobDrainsAfterWaitCopyTimeout(t *testing.T) {
	dir := t.TempDir()
	child := startProcIdentitySleeper(t)
	executor, err := persistExecutorGroup(dir, child.pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		child.kill()
		executor.release()
	})

	// waitCopyBounded disarms the deadline after its final poll, just
	// before waitCopy releases the handle. Drain the Job in that window.
	killed := make(chan struct{})
	close(killed)
	stop := func() {
		child.kill()
		if !waitGroupGoneVerified(child.pid, executor.identity, postKillWaitBound) {
			t.Fatal("Job did not drain after the last poll")
		}
	}
	if result := executor.waitCopy(nil, stop, killed, child.pid); !result.unreapedGroup {
		t.Fatalf("expected the group wait to time out: %+v", result)
	}
	assertWindowsJobReleased(t, executor.identity.JobName)
	if !hasExecutorExitProof(dir, *executor.identity) {
		t.Fatal("released the late-draining Job without publishing its drain proof")
	}
}

func TestWindowsExecutorAttachBeforeResumeCapturesImmediateGrandchild(t *testing.T) {
	for _, usePTY := range []bool{false, true} {
		name := "pipe"
		if usePTY {
			name = "conpty"
		}
		t.Run(name, func(t *testing.T) {
			root := exec.Command(os.Args[0], "-test.run=^TestWindowsJobParentHelper$")
			root.Env = append(os.Environ(), windowsJobParentEnv+"=1", windowsJobImmediateEnv+"=1")
			if !usePTY {
				proc.NewGroup(root)
			}
			suspendExecutorStart(root)

			var input io.WriteCloser
			var output io.Reader
			var session *pty.PTY
			var rootWait func() error
			var outputDrained chan struct{}
			var pidFile string
			if usePTY {
				pidFile = filepath.Join(t.TempDir(), "immediate-grandchild.pid")
				root.Env = append(root.Env, windowsJobPIDFileEnv+"="+pidFile)
				var err error
				session, err = pty.Start(root)
				if err != nil {
					t.Fatal(err)
				}
				input, output, rootWait = session.Master, session.Master, session.Wait
				outputDrained = make(chan struct{})
				go func() {
					defer close(outputDrained)
					_, _ = io.Copy(io.Discard, output)
				}()
			} else {
				stdin, err := root.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				stdout, err := root.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := root.Start(); err != nil {
					t.Fatal(err)
				}
				input, output, rootWait = stdin, stdout, root.Wait
			}
			pid := root.Process.Pid
			var executor trackedExecutor
			t.Cleanup(func() {
				if executor.identity != nil {
					_, _ = terminateOwnedJob(executor.identity.JobName)
					if executor.release != nil {
						executor.release()
					}
				}
				_ = input.Close()
				if session != nil {
					_ = session.Master.Close()
				}
				if outputDrained != nil {
					<-outputDrained
				}
				_ = stopDirectProcess(root.Process)
				_ = rootWait()
			})

			var err error
			executor, err = persistExecutorGroup(t.TempDir(), pid)
			if err != nil {
				t.Fatal(err)
			}
			if err := resumeExecutor(pid); err != nil {
				t.Fatal(err)
			}
			var childPID int
			if usePTY {
				childPID = readWindowsJobPIDFile(t, pidFile)
			} else if _, err := fmt.Fscan(bufio.NewReader(output), &childPID); err != nil || childPID <= 1 {
				t.Fatalf("could not read immediate grandchild PID: %d, %v", childPID, err)
			}
			ownWindowsJobTestChild(t, childPID)
			if _, err := input.Write([]byte("x\r\n")); err != nil {
				t.Fatal(err)
			}
			if err := rootWait(); err != nil {
				t.Fatal(err)
			}
			if outputDrained != nil {
				<-outputDrained
			}
			if state, err := queryOwnedJob(executor.identity.JobName); state != ownedJobAlive || err != nil {
				t.Fatalf("immediate grandchild escaped the Job before parent exit: state=%v err=%v", state, err)
			}

			stop, killed, fired := executor.arm(context.Background(), pid, time.Hour, nil)
			executor.stopPTYGoal(pid)
			result := executor.waitCopy(nil, stop, killed, pid)
			if fired.Load() || result.unreapedGroup || processAlive(childPID) {
				t.Fatalf("owned Job did not terminate the immediate grandchild: %+v", result)
			}
			assertWindowsJobReleased(t, executor.identity.JobName)
		})
	}
}

func runCleanWindowsExecutor(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("cmd", "/C", "exit", "0")
	proc.NewGroup(cmd)
	suspendExecutorStart(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	executor, err := persistExecutorGroup(dir, pid)
	if err != nil {
		_ = stopDirectProcess(cmd.Process)
		_ = cmd.Wait()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = terminateOwnedJob(executor.identity.JobName)
		executor.release()
	})
	if err := resumeExecutor(pid); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if result := executor.waitCopy(nil, nil, nil, pid); result.unreapedGroup {
		t.Fatalf("clean executor exit left an unreaped Job: %+v", result)
	}
	assertWindowsJobReleased(t, executor.identity.JobName)
	if !hasExecutorExitProof(dir, *executor.identity) {
		t.Fatal("released the Job without publishing its drain proof")
	}
}

func TestWindowsOwnedJobReleasedAfterCleanExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd, input, output := startWindowsJobHost(t, ctx, "clean")
	const attemptID = "att-win-clean-job"
	home, db, dir := seedProcIdentityAttempt(t, attemptID, cmd.Process.Pid, time.Now().UTC())
	if _, err := fmt.Fprintln(input, dir); err != nil {
		t.Fatal(err)
	}
	logs, err := io.ReadAll(output)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("clean host: %v\n%s", err, logs)
	}
	rec, state, diag := loadRecordedIdentity(filepath.Join(dir, executorIdentityName), readGroupFile(filepath.Join(dir, executorGroupName)))
	if state != identityFileValid || rec.WindowsUptime <= 0 || executorFromPreviousWindowsBoot(*rec) {
		t.Fatalf("missing same-boot executor identity: %+v diagnostic=%q", rec, diag)
	}
	id := *rec
	if state, err := osQueryOwnedJob(id.JobName); state != ownedJobUnverifiable || !errors.Is(err, errOwnedJobNameMissing) {
		t.Fatalf("expected released Job name to be missing: state=%v err=%v", state, err)
	}
	path := filepath.Join(dir, executorExitedName)
	original := path + ".saved"
	if err := os.Rename(path, original); err != nil {
		t.Fatal(err)
	}
	// The host never committed its final transaction. A different executor's
	// proof must leave the same running claim intact.
	for _, field := range []string{"pid", "start_id", "job_name"} {
		t.Run("wrong "+field, func(t *testing.T) {
			stale := id
			switch field {
			case "pid":
				stale.PID++
			case "start_id":
				stale.StartID = "windows:1"
			case "job_name":
				stale.JobName += "-other"
			}
			if err := persistProcessIdentityFile(path, stale); err != nil {
				t.Fatal(err)
			}
			if _, state, reason, _, _, legacy := executorGroupAlive(dir); state != executorUnverifiable || reason != "job_unverifiable" || legacy {
				t.Fatalf("accepted mismatched proof: state=%v reason=%q legacy=%v", state, reason, legacy)
			}
			if err := ReconcileWithStore(ctx, db, home); err != nil {
				t.Fatal(err)
			}
			if a, err := db.GetAttempt(ctx, attemptID); err != nil || !LiveHost(a) {
				t.Fatalf("lost live claim: attempt=%+v err=%v", a, err)
			}
		})
	}
	if err := os.Rename(original, path); err != nil {
		t.Fatal(err)
	}
	if _, state, _, detail, _, legacy := executorGroupAlive(dir); state != executorGone || legacy {
		t.Fatalf("drained Job: state=%v detail=%q legacy=%v", state, detail, legacy)
	}
	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatal(err)
	}
	if a, err := db.GetAttempt(ctx, attemptID); err != nil || LiveHost(a) || a.EndedAt.IsZero() {
		t.Fatalf("drained executor did not settle on the same boot: attempt=%+v err=%v", a, err)
	}
}

func assertNoWindowsPIDTermination(t *testing.T) {
	t.Helper()
	previous := signalKill
	signalKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			t.Errorf("unexpected numeric Windows signal %d to %d", sig, pid)
			return syscall.EPERM
		}
		return previous(pid, sig)
	}
	t.Cleanup(func() { signalKill = previous })
}

func assertWindowsJobReleased(t *testing.T, name string) {
	t.Helper()
	jobsMu.Lock()
	_, retained := namedJobs[name]
	jobsMu.Unlock()
	if retained {
		t.Fatalf("owned Job %q handle was retained", name)
	}
}
