package host

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// PROC_THREAD_ATTRIBUTE_JOB_LIST, Windows 10+. A post-Start assignment
// cannot contain children that the executor starts before being assigned.
const spikeJobList = 0x0002000d

var spikeCounter = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryPerformanceCounter")

func markSingleShotCloseOnExec(f *os.File) error {
	return windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, 0)
}

func duplicateSpikeHandle(src windows.Handle) (windows.Handle, error) {
	var out windows.Handle
	self := windows.CurrentProcess()
	err := windows.DuplicateHandle(self, src, self, &out, 0, true, windows.DUPLICATE_SAME_ACCESS)
	return out, err
}

func startSingleShotWorker(cmd *exec.Cmd, control, report *os.File) (int, func(), error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, nil, err
	}
	closeJob := func() { _ = windows.CloseHandle(job) }
	started := false
	defer func() {
		if !started {
			closeJob()
		}
	}()
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return 0, nil, err
	}
	for _, h := range []windows.Handle{windows.Handle(control.Fd()), windows.Handle(report.Fd()), job} {
		dup, err := duplicateSpikeHandle(h)
		if err != nil {
			return 0, nil, err
		}
		defer windows.CloseHandle(dup)
		cmd.SysProcAttr.AdditionalInheritedHandles = append(cmd.SysProcAttr.AdditionalInheritedHandles, syscall.Handle(dup))
		cmd.Args = append(cmd.Args, strconv.FormatUint(uint64(dup), 10))
	}
	// Drop these parent copies immediately. In particular, an extra report
	// writer would hide the death of the only valid supervisor until cutoff.
	if err := cmd.Start(); err != nil {
		return 0, nil, err
	}
	started = true
	return int(job), closeJob, nil
}

func singleShotWorkerHandles(args []string) (*os.File, *os.File, int, func(), bool) {
	if len(args) != 3 {
		return nil, nil, 0, nil, false
	}
	var hs [3]windows.Handle
	for i, a := range args {
		n, err := strconv.ParseUint(a, 10, strconv.IntSize-1)
		if err != nil || n <= 4 {
			return nil, nil, 0, nil, false
		}
		hs[i] = windows.Handle(n)
	}
	if hs[0] == hs[1] || hs[0] == hs[2] || hs[1] == hs[2] ||
		windows.SetHandleInformation(hs[2], windows.HANDLE_FLAG_INHERIT, 0) != nil || singleShotOwnedGroupAlive(int(hs[2])) {
		return nil, nil, 0, nil, false
	}
	return os.NewFile(uintptr(hs[0]), "protected-spike-control"), os.NewFile(uintptr(hs[1]), "protected-spike-report"), int(hs[2]), func() { _ = windows.CloseHandle(hs[2]) }, true
}

func singleShotParentGroup(owner int) (int, error) {
	if owner <= 1 || os.Getppid() != owner {
		return 0, errors.New("protected spike worker lacks its host parent")
	}
	return 0, nil
}

// The supervisor itself is never in the executor job.
func leaveSingleShotGroup(int, int) error { return nil }
func killSingleShotOwnGroup()             {}

func killSingleShotOwnedGroup(job int) {
	_ = windows.TerminateJobObject(windows.Handle(job), 137)
}

func singleShotOwnedGroupAlive(job int) bool {
	var info jobAccounting
	return windows.QueryInformationJobObject(windows.Handle(job), windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil) != nil || info.ActiveProcesses != 0
}

func singleShotNoStartClean(job int) bool { return !singleShotOwnedGroupAlive(job) }

func singleShotMonotonicTick() int64 {
	var stamp int64
	r, _, _ := spikeCounter.Call(uintptr(unsafe.Pointer(&stamp)))
	if r == 0 {
		return 0
	}
	return stamp
}

func spikeEnvironment(env []string) ([]uint16, error) {
	// CreateProcess doesn't add the standard Windows environment fallback which os/exec provides.
	hasRoot := false
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		hasRoot = hasRoot || strings.EqualFold(key, "SYSTEMROOT")
	}
	if !hasRoot && os.Getenv("SYSTEMROOT") != "" {
		env = append(env, "SYSTEMROOT="+os.Getenv("SYSTEMROOT"))
	}
	sort.Slice(env, func(i, j int) bool { return strings.ToUpper(env[i]) < strings.ToUpper(env[j]) })
	var block []uint16
	for _, entry := range env {
		value, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, err
		}
		block = append(block, value...)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	return append(block, 0), nil
}

func startSingleShotExecutor(cmd *exec.Cmd, group int, canStart func() string) (func() singleShotExitResult, string, error) {
	if stop := canStart(); stop != "" {
		return nil, stop, nil
	}
	path, err := windows.UTF16PtrFromString(cmd.Path)
	if err != nil {
		return nil, "", err
	}
	line, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(cmd.Args))
	if err != nil {
		return nil, "", err
	}
	dir, err := windows.UTF16PtrFromString(cmd.Dir)
	if err != nil {
		return nil, "", err
	}
	env, err := spikeEnvironment(cmd.Env)
	if err != nil {
		return nil, "", err
	}
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return nil, "", err
	}
	defer attrs.Delete()
	job := windows.Handle(group)
	if err := attrs.Update(spikeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return nil, "", fmt.Errorf("protected spike Windows Job List unavailable: %w", err)
	}
	// The only handles inherited by the executor are its three stdio streams.
	// Never pass it a Job handle (which would defeat kill-on-last-close) or a receipt pipe.
	var ioHandles [3]windows.Handle
	output := []any{cmd.Stdin, cmd.Stdout, cmd.Stderr}
	for i, stream := range output {
		f, ok := stream.(*os.File)
		if !ok || f == nil {
			return nil, "", errors.New("protected spike must have file-backed standard streams")
		}
		h, err := duplicateSpikeHandle(windows.Handle(f.Fd()))
		if err != nil {
			return nil, "", err
		}
		ioHandles[i] = h
		defer windows.CloseHandle(h)
		runtime.KeepAlive(f)
	}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&ioHandles[0]), unsafe.Sizeof(ioHandles)); err != nil {
		return nil, "", err
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = ioHandles[0], ioHandles[1], ioHandles[2]
	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED)
	if err := windows.CreateProcess(path, line, nil, nil, true, flags, &env[0], dir, &si.StartupInfo, &pi); err != nil {
		return nil, "", err
	}
	defer windows.CloseHandle(pi.Thread)
	abort := func() {
		killSingleShotOwnedGroup(group)
		_, _ = windows.WaitForSingleObject(pi.Process, 500)
		_ = windows.CloseHandle(pi.Process)
	}
	if stop := canStart(); stop != "" {
		abort()
		return nil, stop, nil
	}
	if n, err := windows.ResumeThread(pi.Thread); err != nil || n != 1 {
		abort()
		return nil, "", fmt.Errorf("protected spike Windows executor failed to resume (suspend count %d, error %v)", n, err)
	}
	return func() singleShotExitResult {
		defer windows.CloseHandle(pi.Process)
		event, err := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		if err != nil || event != windows.WAIT_OBJECT_0 {
			return singleShotExitResult{err: fmt.Errorf("protected spike Windows process wait %d: %v", event, err)}
		}
		var raw uint32
		if err := windows.GetExitCodeProcess(pi.Process, &raw); err != nil {
			return singleShotExitResult{err: err}
		}
		exit := int(raw)
		return singleShotExitResult{exit: &exit}
	}, "", nil
}
