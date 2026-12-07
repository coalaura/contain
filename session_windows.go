//go:build windows

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	jobNewProcess        = 6
	processShutdownGrace = 30 * time.Second
)

type sessionJobAccounting struct {
	userTime       int64
	kernelTime     int64
	periodUserTime int64
	periodKernel   int64
	pageFaults     uint32
	total          uint32
	active         uint32
	terminated     uint32
}

type sessionJobCompletion struct {
	key  uintptr
	port windows.Handle
}

type sessionJobProcess struct {
	handle windows.Handle
	pid    uint32
}

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

func newSessionPipe() (*os.File, *os.File, error) {
	var (
		reader windows.Handle
		writer windows.Handle
	)

	err := windows.CreatePipe(&reader, &writer, nil, 0)
	if err != nil {
		return nil, nil, err
	}

	return os.NewFile(uintptr(reader), "session-read"), os.NewFile(uintptr(writer), "session-write"), nil
}

func configureSupervisor(cmd *exec.Cmd, lifetime, ready *os.File) error {
	flags := uint32(windows.CREATE_NO_WINDOW)

	var inJob int32

	result, _, callErr := isProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&inJob)))
	if result == 0 {
		return fmt.Errorf("query inherited job: %w", callErr)
	}

	if inJob != 0 {
		var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION

		err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil)
		if err != nil {
			return fmt.Errorf("query inherited job limits: %w", err)
		}

		switch {
		case limits.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK != 0:
			flags |= windows.CREATE_BREAKAWAY_FROM_JOB
		case limits.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK != 0:
		default:
			return fmt.Errorf("the host job forbids breakaway; cannot launch an independent session supervisor")
		}
	}

	cmd.Args = append([]string{cmd.Path, supervisorArgument, "0", "0", sessionColorArgument()}, os.Args[1:]...)

	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: flags,
	}

	return nil
}

func startSupervisor(cmd *exec.Cmd, lifetime, ready, input *os.File) error {
	err := cmd.Start()
	if err != nil {
		return err
	}

	err = transferSessionPipes(cmd, lifetime, ready, input)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
	}

	return err
}

func transferSessionPipes(cmd *exec.Cmd, lifetime, ready, input *os.File) error {
	process, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return err
	}

	defer windows.CloseHandle(process)

	// Duplicate directly into the waiting child, with inheritance disabled.
	// No inheritable lifetime handle exists even during concurrent launches.
	var handles [2]windows.Handle

	files := [2]*os.File{lifetime, ready}

	for index, file := range files {
		err = windows.DuplicateHandle(windows.CurrentProcess(), windows.Handle(file.Fd()), process, &handles[index], 0, false, windows.DUPLICATE_SAME_ACCESS)
		if err != nil {
			return err
		}
	}

	var frame [16]byte

	binary.LittleEndian.PutUint64(frame[:8], uint64(handles[0]))
	binary.LittleEndian.PutUint64(frame[8:], uint64(handles[1]))

	_, err = input.Write(frame[:])
	return err
}

func protectSessionPipe(handle uintptr) error {
	return windows.SetHandleInformation(windows.Handle(handle), windows.HANDLE_FLAG_INHERIT, 0)
}

func isolateSupervisor() error {
	var inJob int32

	result, _, callErr := isProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&inJob)))
	if result == 0 {
		return fmt.Errorf("query supervisor job: %w", callErr)
	}

	if inJob != 0 {
		return fmt.Errorf("supervisor still belongs to an inherited job; independent shutdown is unavailable")
	}

	job, err := createSessionJob()
	if err != nil {
		return err
	}

	// Join before launching OpenVMM: membership is inherited atomically at
	// process creation, so no worker can race assignment. The sole job handle
	// is non-inheritable and lives until supervisor process exit.
	err = windows.AssignProcessToJobObject(job, windows.CurrentProcess())
	if err != nil {
		windows.CloseHandle(job)

		return fmt.Errorf("join session job: %w", err)
	}

	return nil
}

func startSessionProcess(cmd *exec.Cmd, exited chan<- struct{}) (<-chan error, error) {
	job, err := createSessionJob()
	if err != nil {
		return nil, err
	}

	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if err != nil {
		windows.CloseHandle(job)

		return nil, err
	}

	completion := sessionJobCompletion{key: 1, port: port}

	_, err = windows.SetInformationJobObject(job, windows.JobObjectAssociateCompletionPortInformation, uintptr(unsafe.Pointer(&completion)), uint32(unsafe.Sizeof(completion)))
	if err != nil {
		windows.CloseHandle(port)
		windows.CloseHandle(job)

		return nil, err
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}

	canceled, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(port)
		windows.CloseHandle(job)

		return nil, err
	}

	var (
		launch         sync.Mutex
		termination    time.Time
		terminationErr error
	)

	closed := false

	launch.Lock()

	cmd.Cancel = func() error {
		launch.Lock()
		defer launch.Unlock()

		if closed {
			return os.ErrProcessDone
		}

		if termination.IsZero() {
			termination = time.Now()
			terminationErr = windows.SetEvent(canceled)
		}

		err := windows.TerminateJobObject(job, 1)
		terminationErr = errors.Join(terminationErr, err)

		return err
	}

	err = cmd.Start()
	if err != nil {
		launch.Unlock()

		windows.CloseHandle(port)
		windows.CloseHandle(job)
		windows.CloseHandle(canceled)

		return nil, err
	}

	process, openErr := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if openErr == nil {
		err = assignSessionProcess(job, uint32(cmd.Process.Pid))
	} else {
		err = openErr
	}

	if err != nil {
		killErr := cmd.Process.Kill()
		terminationErr = errors.Join(terminationErr, killErr)
		termination = time.Now()
		terminationErr = errors.Join(terminationErr, windows.SetEvent(canceled))
	}

	launch.Unlock()

	done := make(chan error, 1)

	go func() {
		defer windows.CloseHandle(port)
		defer windows.CloseHandle(canceled)

		if process != 0 {
			defer windows.CloseHandle(process)
		}

		waitErr := waitSessionProcess(process, canceled, &launch, &termination)
		if waitErr == nil {
			close(exited)
		}

		launch.Lock()

		// Kill remaining workers even after normal root exit, before callers
		// release image locks or remove the session's temporary files.
		killErr := windows.TerminateJobObject(job, 1)
		cleanupErr := errors.Join(waitErr, terminationErr, killErr, waitSessionJob(job, port))
		closed = true
		closeErr := windows.CloseHandle(job)

		launch.Unlock()

		var processErr error

		if waitErr == nil {
			processErr = cmd.Wait()
		}

		if cleanupErr != nil {
			done <- errors.Join(err, processErr, &processCleanupError{err: errors.Join(cleanupErr, closeErr)})

			return
		}

		done <- errors.Join(err, processErr, closeErr)
	}()

	return done, nil
}

func waitSessionProcess(process, canceled windows.Handle, mutex *sync.Mutex, termination *time.Time) error {
	handles := []windows.Handle{process, canceled}

	status, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
	if err != nil {
		return fmt.Errorf("wait for OpenVMM: %w", err)
	}

	if status == windows.WAIT_OBJECT_0 {
		return nil
	}

	if status != windows.WAIT_OBJECT_0+1 {
		return fmt.Errorf("unexpected OpenVMM wait status: %d", status)
	}

	mutex.Lock()
	remaining := max(processShutdownGrace-time.Since(*termination), 0)
	mutex.Unlock()

	timeout := uint32((remaining + time.Millisecond - 1) / time.Millisecond)

	status, err = windows.WaitForSingleObject(process, timeout)
	if err != nil {
		return fmt.Errorf("confirm OpenVMM termination: %w", err)
	}

	if status != windows.WAIT_OBJECT_0 {
		return errors.New("OpenVMM did not exit after termination")
	}

	return nil
}

func waitSessionJob(job, port windows.Handle) error {
	// An empty job can still have terminating workers whose kernel resources
	// have not been released. VM teardown gets its own budget, not the short
	// console and pipe-drain timeout.
	deadline := time.Now().Add(processShutdownGrace)
	processes := make([]sessionJobProcess, 0, 8)

	defer func() {
		for _, process := range processes {
			windows.CloseHandle(process.handle)
		}
	}()

	for {
		var (
			message uint32
			key     uintptr
			pid     uintptr
		)

		// Job notifications put a PID, not an OVERLAPPED pointer, in this slot.
		err := windows.GetQueuedCompletionStatus(port, &message, &key, (**windows.Overlapped)(unsafe.Pointer(&pid)), 10)
		if err != nil && !errors.Is(err, windows.WAIT_TIMEOUT) {
			return fmt.Errorf("wait for OpenVMM job completion: %w", err)
		}

		if err == nil {
			if message == jobNewProcess {
				process, openErr := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
				if openErr != nil && !errors.Is(openErr, windows.ERROR_INVALID_PARAMETER) {
					return fmt.Errorf("open OpenVMM worker for exit confirmation: %w", openErr)
				}

				if openErr == nil {
					var member int32

					ok, _, queryErr := isProcessInJob.Call(uintptr(process), uintptr(job), uintptr(unsafe.Pointer(&member)))
					if ok == 0 {
						windows.CloseHandle(process)

						return queryErr
					}

					if member != 0 {
						processes = append(processes, sessionJobProcess{handle: process, pid: uint32(pid)})
					} else {
						// A PID reused outside this job belongs to an unrelated
						// process. The original process has already disappeared.
						windows.CloseHandle(process)
					}
				}
			}
		}

		// Notifications are best-effort hints for retaining process handles,
		// not a completion ledger. Drain available hints before accepting the
		// authoritative active count, even if NEW_PROCESS or ACTIVE_PROCESS_ZERO
		// notifications were lost.
		drained := errors.Is(err, windows.WAIT_TIMEOUT)

		var accounting sessionJobAccounting

		err = windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil)
		if err != nil {
			return fmt.Errorf("query OpenVMM job completion: %w", err)
		}

		if drained && accounting.active == 0 {
			allExited := true

			for _, process := range processes {
				status, waitErr := windows.WaitForSingleObject(process.handle, 0)
				if waitErr != nil {
					return fmt.Errorf("confirm OpenVMM worker %d termination: %w", process.pid, waitErr)
				}

				if status != windows.WAIT_OBJECT_0 {
					allExited = false

					break
				}
			}

			if allExited {
				return nil
			}
		}

		if !time.Now().Before(deadline) {
			pending := make([]uint32, 0, len(processes))

			for _, process := range processes {
				status, waitErr := windows.WaitForSingleObject(process.handle, 0)
				if waitErr != nil {
					return fmt.Errorf("confirm OpenVMM worker %d termination: %w", process.pid, waitErr)
				}

				if status != windows.WAIT_OBJECT_0 {
					pending = append(pending, process.pid)
				}
			}

			return fmt.Errorf("OpenVMM job completion unconfirmed after %s: %d active processes, pending worker PIDs %v, notifications drained: %t", processShutdownGrace, accounting.active, pending, drained)
		}
	}
}

func createSessionJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("create session job: %w", err)
	}

	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE

	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	if err != nil {
		windows.CloseHandle(job)

		return 0, fmt.Errorf("configure session job: %w", err)
	}

	return job, nil
}

func assignSessionProcess(job windows.Handle, pid uint32) error {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return err
	}

	defer windows.CloseHandle(process)

	err = windows.AssignProcessToJobObject(job, process)
	if err != nil {
		return fmt.Errorf("assign OpenVMM to session job: %w", err)
	}

	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}

	defer windows.CloseHandle(snapshot)

	var entry windows.ThreadEntry32

	entry.Size = uint32(unsafe.Sizeof(entry))

	err = windows.Thread32First(snapshot, &entry)

	for err == nil {
		if entry.OwnerProcessID == pid {
			thread, openErr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if openErr != nil {
				return openErr
			}

			_, resumeErr := windows.ResumeThread(thread)
			windows.CloseHandle(thread)

			return resumeErr
		}

		err = windows.Thread32Next(snapshot, &entry)
	}

	return fmt.Errorf("locate suspended OpenVMM thread: %w", err)
}
