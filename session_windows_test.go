package main

import (
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestSessionJobWithoutNotifications(t *testing.T) {
	job, err := createSessionJob()
	if err != nil {
		t.Fatal(err)
	}

	defer windows.CloseHandle(job)

	// Leave the port unassociated to simulate losing every notification.
	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}

	defer windows.CloseHandle(port)

	cmd := exec.CommandContext(t.Context(), "cmd.exe", "/c", "exit", "0")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}

	err = cmd.Start()
	if err != nil {
		t.Fatal(err)
	}

	err = assignSessionProcess(job, uint32(cmd.Process.Pid))
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal(err)
	}

	err = cmd.Wait()
	if err != nil {
		t.Fatal(err)
	}

	err = waitSessionJob(job, port)
	if err != nil {
		t.Fatal(err)
	}
}
