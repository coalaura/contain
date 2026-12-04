//go:build windows

package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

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

	cmd.Args = append([]string{cmd.Path, supervisorArgument, "0", "0"}, os.Args[1:]...)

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

func startSessionProcess(cmd *exec.Cmd) (<-chan error, error) {
	job, err := createSessionJob()
	if err != nil {
		return nil, err
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}

	var launch sync.Mutex

	launch.Lock()

	cmd.Cancel = func() error {
		launch.Lock()
		defer launch.Unlock()

		return windows.TerminateJobObject(job, 1)
	}

	err = cmd.Start()
	if err != nil {
		launch.Unlock()

		windows.CloseHandle(job)

		return nil, err
	}

	err = assignSessionProcess(job, uint32(cmd.Process.Pid))
	launch.Unlock()

	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		windows.CloseHandle(job)

		return nil, err
	}

	done := make(chan error, 1)

	go func() {
		err := cmd.Wait()

		// Kill remaining workers even after normal root exit, before callers
		// release image locks or remove the session's temporary files.
		windows.TerminateJobObject(job, 1)
		windows.CloseHandle(job)

		done <- err
	}()

	return done, nil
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
