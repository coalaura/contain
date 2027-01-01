package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

const supervisorRefused = windows.WSAECONNREFUSED

func configureViewer(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

func configureImageSupervisor(command *exec.Cmd) error {
	return configureSupervisor(command, nil, nil)
}

func checkSessionDirectory(directory string, restrict bool) error {
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}

	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("session directory must be a real directory")
	}

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}

	security, err := windows.GetNamedSecurityInfo(directory, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}

	if security == nil {
		return errors.New("session directory has no security descriptor")
	}

	owner, _, err := security.Owner()
	if err != nil {
		return err
	}

	if owner == nil || !owner.Equals(user.User.Sid) {
		return errors.New("session directory belongs to another owner")
	}

	if !restrict {
		return nil
	}

	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return err
	}

	acl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}

	return windows.SetNamedSecurityInfo(directory, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}
