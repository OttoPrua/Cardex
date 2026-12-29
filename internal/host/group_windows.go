//go:build windows

package host

import (
	"errors"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows has no process groups. Each executor is put in a named job object
// while its primary thread is suspended; its descendants inherit the job even
// after the executor itself exits, so a deadline, a cancel or reconcile can still end
// the whole tree. taskkill /T cannot: it walks parent pids, and an orphan's
// parent is gone.

var (
	jobsMu sync.Mutex
	// jobs keeps legacy PID-keyed job handles (e.g. browser) open for this
	// host's lifetime.
	jobs = map[int]windows.Handle{}
	// namedJobs keeps identity-scoped executor job handles open for this host's
	// lifetime, keyed by unique job name so recycled PIDs never collide.
	namedJobs = map[string]windows.Handle{}

	procOpenJobObjectW       = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenJobObjectW")
	procGetProcessIDOfThread = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIdOfThread")
)

const (
	jobObjectAllAccess       = 0x1F001F
	jobObjectQueryAccess     = 0x0004
	jobObjectTerminateAccess = 0x0008
)

func suspendExecutorStart(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
}

func resumeExecutor(pid int) error {
	thread, err := openExecutorThread(pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(thread)
	n, err := windows.ResumeThread(thread)
	if err != nil {
		return fmt.Errorf("resume executor %d primary thread: %w", pid, err)
	}
	if n != 1 {
		return fmt.Errorf("resume executor %d primary thread: suspend count %d, want 1", pid, n)
	}
	return nil
}

func openExecutorThread(pid int) (windows.Handle, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return 0, fmt.Errorf("enumerate executor %d threads: %w", pid, err)
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	if err := windows.Thread32First(snapshot, &entry); err != nil {
		return 0, fmt.Errorf("enumerate executor %d threads: %w", pid, err)
	}
	var threadID uint32
	for {
		if entry.OwnerProcessID == uint32(pid) {
			if threadID != 0 {
				return 0, fmt.Errorf("executor %d has multiple threads before resume", pid)
			}
			threadID = entry.ThreadID
		}
		err := windows.Thread32Next(snapshot, &entry)
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("enumerate executor %d threads: %w", pid, err)
		}
	}
	if threadID == 0 {
		return 0, fmt.Errorf("executor %d primary thread not found", pid)
	}
	thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME|windows.THREAD_QUERY_LIMITED_INFORMATION, false, threadID)
	if err != nil {
		return 0, fmt.Errorf("open executor %d primary thread: %w", pid, err)
	}
	ownerPID, _, callErr := procGetProcessIDOfThread.Call(uintptr(thread))
	if ownerPID == 0 {
		_ = windows.CloseHandle(thread)
		if callErr == nil || callErr == windows.ERROR_SUCCESS {
			callErr = windows.ERROR_INVALID_HANDLE
		}
		return 0, fmt.Errorf("verify executor %d primary thread: %w", pid, callErr)
	}
	if uint32(ownerPID) != uint32(pid) {
		_ = windows.CloseHandle(thread)
		return 0, fmt.Errorf("executor %d primary thread %d belongs to process %d", pid, threadID, ownerPID)
	}
	return thread, nil
}

func jobName(pid int) *uint16 {
	p, _ := windows.UTF16PtrFromString(`Local\cardex-exec-` + strconv.Itoa(pid))
	return p
}

// joinGroup creates the executor's job and assigns pid to it. A failure leaves
// the taskkill tree walk as the only way to stop the group. The returned
// release closure removes and closes this job handle when no active processes
// remain in it and pid still maps to the same handle.
func joinGroup(pid int) (release func(), err error) {
	if pid <= 1 {
		return func() {}, nil
	}
	job, err := windows.CreateJobObject(nil, jobName(pid))
	if err != nil {
		return func() {}, err
	}
	ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return func() {}, err
	}
	defer windows.CloseHandle(ph)
	if err := windows.AssignProcessToJobObject(job, ph); err != nil {
		_ = windows.CloseHandle(job)
		return func() {}, err
	}
	jobsMu.Lock()
	if old, ok := jobs[pid]; ok {
		_ = windows.CloseHandle(old)
	}
	jobs[pid] = job
	jobsMu.Unlock()
	return func() {
		releaseJob(pid, job)
	}, nil
}

// joinGroupWithIdentity creates an identity-scoped Windows Job Object bound to
// (id.PID, id.StartID), verifying the target process handle's creation time
// before assigning it so a recycled PID can never be attached to the job.
func joinGroupWithIdentity(id processIdentity) (name string, release func(), err error) {
	name = windowsExecutorJobName(id)
	if id.PID <= 1 || name == "" {
		return "", func() {}, errors.New("invalid process identity for windows job")
	}
	ph, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(id.PID))
	if err != nil {
		return "", func() {}, err
	}
	defer windows.CloseHandle(ph)
	curID, err := windowsStartIDFromHandle(ph)
	if err != nil {
		return "", func() {}, err
	}
	if curID != id.StartID {
		return "", func() {}, fmt.Errorf("pid %d recycled before job attach (%q != %q)", id.PID, id.StartID, curID)
	}
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return "", func() {}, err
	}
	job, err := windows.CreateJobObject(nil, namePtr)
	if err != nil {
		return "", func() {}, err
	}
	if err := windows.AssignProcessToJobObject(job, ph); err != nil {
		_ = windows.CloseHandle(job)
		return "", func() {}, err
	}
	jobsMu.Lock()
	if old, ok := namedJobs[name]; ok {
		_ = windows.CloseHandle(old)
	}
	namedJobs[name] = job
	jobsMu.Unlock()
	return name, func() {
		releaseNamedJob(name, job)
	}, nil
}

func init() {
	releaseDrainedJob = func(dir string, id processIdentity) {
		jobsMu.Lock()
		defer jobsMu.Unlock()
		releaseNamedJobLocked(id.JobName, namedJobs[id.JobName], func() {
			if dir == "" {
				return
			}
			if err := persistProcessIdentityFile(filepath.Join(dir, executorExitedName), id); err != nil {
				log.Printf("record drained executor Job %q: %v", id.JobName, err)
			}
		})
	}
}

func releaseNamedJob(name string, job windows.Handle) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	releaseNamedJobLocked(name, job, nil)
}

func releaseNamedJobLocked(name string, job windows.Handle, beforeClose func()) {
	if job == 0 || namedJobs[name] != job {
		return
	}
	var info jobAccounting
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return
	}
	if info.ActiveProcesses != 0 {
		return
	}
	if beforeClose != nil {
		beforeClose()
	}
	delete(namedJobs, name)
	_ = windows.CloseHandle(job)
}

func openJobByName(name string, access uint32) (windows.Handle, error) {
	ptr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	r, _, callErr := procOpenJobObjectW.Call(uintptr(access), 0, uintptr(unsafe.Pointer(ptr)))
	if r == 0 {
		if callErr == nil || callErr == windows.ERROR_SUCCESS {
			return 0, windows.ERROR_FILE_NOT_FOUND
		}
		return 0, callErr
	}
	return windows.Handle(r), nil
}

func osQueryOwnedJob(name string) (ownedJobState, error) {
	job, err := openJobByName(name, jobObjectQueryAccess)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return ownedJobUnverifiable, errOwnedJobNameMissing
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return ownedJobUnverifiable, syscall.EPERM
		}
		return ownedJobUnverifiable, err
	}
	defer windows.CloseHandle(job)
	var info jobAccounting
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return ownedJobUnverifiable, err
	}
	if info.ActiveProcesses == 0 {
		return ownedJobGone, nil
	}
	return ownedJobAlive, nil
}

func osTerminateOwnedJob(name string) (ownedJobState, error) {
	job, err := openJobByName(name, jobObjectQueryAccess|jobObjectTerminateAccess)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return ownedJobUnverifiable, errOwnedJobNameMissing
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return ownedJobUnverifiable, syscall.EPERM
		}
		return ownedJobUnverifiable, err
	}
	defer windows.CloseHandle(job)
	if err := windows.TerminateJobObject(job, 1); err != nil {
		return ownedJobUnverifiable, err
	}
	return ownedJobGone, nil
}

func releaseJob(pid int, job windows.Handle) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if jobs[pid] != job {
		return
	}
	var info jobAccounting
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return
	}
	if info.ActiveProcesses != 0 {
		return
	}
	delete(jobs, pid)
	_ = windows.CloseHandle(job)
}

func openJob(pid int) (windows.Handle, bool) {
	r, _, _ := procOpenJobObjectW.Call(jobObjectAllAccess, 0, uintptr(unsafe.Pointer(jobName(pid))))
	if r == 0 {
		return 0, false
	}
	return windows.Handle(r), true
}

type jobAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// signalJob handles a group signal through pid's job. ok is false when pid
// has no job, so the caller falls back to the process tree.
func signalJob(pid int, sig syscall.Signal) (err error, ok bool) {
	job, found := openJob(pid)
	if !found {
		return nil, false
	}
	defer windows.CloseHandle(job)
	if sig == 0 {
		var info jobAccounting
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
			return err, true
		}
		if info.ActiveProcesses == 0 {
			return syscall.ESRCH, true
		}
		return nil, true
	}
	if err := windows.TerminateJobObject(job, 1); err != nil {
		return err, true
	}
	return nil, true
}
